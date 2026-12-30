// Package token4ovdb mints GitHub App installation access tokens for OVDB
// space grants, per "Decision 3 — Token lifecycle" of
// backstage/docs/roadmaps/ovdb-access-tokens-grants.md:
//
//	sign a short-lived app JWT (RS256, <10 min) with the app private key ->
//	POST /app/installations/{installationID}/access_tokens down-scoped at mint
//	time to the grant's single repo + contents permission -> receive a 1-hour
//	installation token, cached in process memory only.
//
// Nothing is ever persisted: a restart just re-mints. The only durable secret
// is the app private key held in env/secret manager.
package token4ovdb

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/internal/githubapi"
)

// TokenProvider supplies a GitHub token per request/refresh. It intentionally
// matches the token-provider seam of dalgo2ingitdb4github (do NOT import that
// module from here) so a Minter's Provider can be plugged into it directly.
type TokenProvider interface {
	Token(ctx context.Context) (token string, err error)
}

const (
	// DefaultGitHubAPIBaseURL is the GitHub REST API root.
	DefaultGitHubAPIBaseURL = githubapi.DefaultBaseURL

	// appJWTLifetime keeps the app JWT under GitHub's 10-minute maximum.
	appJWTLifetime = 9 * time.Minute

	// appJWTBackdate protects against clock drift, per GitHub docs recommendation.
	appJWTBackdate = time.Minute

	// tokenRefreshMargin: cached installation tokens are refreshed when less
	// than this remains to expiry (GitHub issues 1-hour tokens).
	tokenRefreshMargin = 5 * time.Minute
)

// Minter signs GitHub App JWTs and exchanges them for repo-scoped installation
// access tokens, caching the tokens in memory only.
type Minter struct {
	appID      string
	privateKey *rsa.PrivateKey

	// seams for testing
	apiBaseURL string
	httpClient *http.Client
	now        func() time.Time

	mu    sync.Mutex
	cache map[installationTokenCacheKey]cachedInstallationToken
}

type installationTokenCacheKey struct {
	installationID int64
	repo           string
	repositoryID   int64
	permissions    string
}

type cachedInstallationToken struct {
	token     string
	expiresAt time.Time
}

// InstallationPermissions is the exact permission set requested for one
// short-lived GitHub App installation token. It is part of the in-memory cache
// key so a broader onboarding token can never satisfy a narrower export token
// request (or vice versa).
type InstallationPermissions map[string]string

var ContentsWritePermissions = InstallationPermissions{"contents": "write"}

// AutoSavePermissions is the least-privilege permission set required to
// inspect one repository by ID and commit allowlisted Space records.
var AutoSavePermissions = InstallationPermissions{
	"contents": "write",
	"metadata": "read",
}

var RepositoryInspectionPermissions = InstallationPermissions{
	"contents": "read",
	"metadata": "read",
}

var OnboardingPermissions = InstallationPermissions{
	"contents":      "write",
	"pull_requests": "write",
	"workflows":     "write",
}

var OnboardingStatusPermissions = InstallationPermissions{
	"checks":        "read",
	"contents":      "read",
	"metadata":      "read",
	"pull_requests": "read",
}

// MinterOption customizes a Minter (mostly for tests).
type MinterOption func(m *Minter)

// WithAPIBaseURL overrides the GitHub API base URL (e.g. an httptest server).
func WithAPIBaseURL(baseURL string) MinterOption {
	return func(m *Minter) {
		m.apiBaseURL = strings.TrimSuffix(baseURL, "/")
	}
}

// WithHTTPClient overrides the HTTP client used to call GitHub.
func WithHTTPClient(client *http.Client) MinterOption {
	return func(m *Minter) {
		m.httpClient = client
	}
}

// WithNow overrides the clock (for cache-expiry tests).
func WithNow(now func() time.Time) MinterOption {
	return func(m *Minter) {
		m.now = now
	}
}

// NewMinter creates a Minter from a GitHub App ID and its private key.
// privateKeyPEM may be raw PEM or base64-encoded PEM (the base64 form allows
// storing the key in single-line env vars, e.g. GAE app.yaml).
func NewMinter(appID string, privateKeyPEM []byte, options ...MinterOption) (*Minter, error) {
	if strings.TrimSpace(appID) == "" {
		return nil, errors.New("GitHub App ID is required")
	}
	if len(bytes.TrimSpace(privateKeyPEM)) == 0 {
		return nil, errors.New("GitHub App private key is required")
	}
	if !bytes.Contains(privateKeyPEM, []byte("-----BEGIN")) {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(privateKeyPEM)))
		if err != nil {
			return nil, fmt.Errorf("GitHub App private key is neither PEM nor base64-encoded PEM: %w", err)
		}
		privateKeyPEM = decoded
	}
	privateKey, err := jwt.ParseRSAPrivateKeyFromPEM(privateKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to parse GitHub App private key: %w", err)
	}
	m := &Minter{
		appID:      appID,
		privateKey: privateKey,
		apiBaseURL: DefaultGitHubAPIBaseURL,
		httpClient: http.DefaultClient,
		now:        time.Now,
		cache:      make(map[installationTokenCacheKey]cachedInstallationToken),
	}
	for _, o := range options {
		o(m)
	}
	return m, nil
}

// NewMinterFromEnv creates a Minter from the OVDB_GITHUB_APP_ID and
// OVDB_GITHUB_APP_PRIVATE_KEY environment variables.
func NewMinterFromEnv(options ...MinterOption) (*Minter, error) {
	appID := os.Getenv(const4ovdb.EnvGitHubAppID)
	if appID == "" {
		return nil, fmt.Errorf("environment variable %s is not set", const4ovdb.EnvGitHubAppID)
	}
	privateKey := os.Getenv(const4ovdb.EnvGitHubAppPrivateKey)
	if privateKey == "" {
		return nil, fmt.Errorf("environment variable %s is not set", const4ovdb.EnvGitHubAppPrivateKey)
	}
	return NewMinter(appID, []byte(privateKey), options...)
}

// AppJWT builds the short-lived GitHub App JWT (RS256, <10 min expiry) used to
// authenticate as the app itself when minting installation tokens.
// https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-json-web-token-jwt-for-a-github-app
func (m *Minter) AppJWT() (string, error) {
	now := m.now()
	claims := jwt.RegisteredClaims{
		Issuer:    m.appID,
		IssuedAt:  jwt.NewNumericDate(now.Add(-appJWTBackdate)),
		ExpiresAt: jwt.NewNumericDate(now.Add(appJWTLifetime)),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := token.SignedString(m.privateKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign GitHub App JWT: %w", err)
	}
	return signed, nil
}

// installationTokenRequest narrows the minted token to a single repo (by name
// or numeric ID) and exact permissions (least privilege at mint time).
type installationTokenRequest struct {
	Repositories  []string          `json:"repositories,omitempty"`
	RepositoryIDs []int64           `json:"repository_ids,omitempty"`
	Permissions   map[string]string `json:"permissions"`
}

type installationTokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// InstallationTokenError is returned by InstallationToken when GitHub rejects the
// mint request with a non-201 status. It carries the HTTP status so callers can
// distinguish an authoritative access failure (the grant is dead) from a
// transient/server/rate-limit error that should not touch the grant. It never
// carries a token value — a GitHub error response body has none.
type InstallationTokenError struct {
	// StatusCode is the HTTP status GitHub returned.
	StatusCode int
	// InstallationID is the installation the mint was attempted for.
	InstallationID int64
	// Body is the (token-free) GitHub error response body, for diagnostics.
	Body string
	// RateLimited is true when GitHub rejected the request due to primary or
	// secondary rate limiting (HTTP 429 or rate-limited HTTP 403).
	RateLimited bool
	// WaitAfter is how long the caller should wait before retrying when RateLimited is true.
	WaitAfter time.Duration
}

func (e *InstallationTokenError) Error() string {
	return fmt.Sprintf("GitHub installation token endpoint returned status %d for installation %d: %s",
		e.StatusCode, e.InstallationID, e.Body)
}

// IsGrantRevoked reports whether the status means the Sneat platform's access is
// authoritatively gone and the grant should be marked broken: 401 Unauthorized
// (app JWT / installation rejected), non-rate-limit 403 Forbidden (installation
// suspended), 404 Not Found (installation deleted), or 422 Unprocessable Entity
// (the repository was removed from the installation, or a permission withdrawn). Rate limits (429 or rate-limited 403) and other codes (5xx, network) are
// transient and must not flip the grant.
func (e *InstallationTokenError) IsGrantRevoked() bool {
	if e.RateLimited {
		return false
	}
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// InstallationToken returns an installation access token scoped to the given
// single repo ("owner/name") with `contents: write` permission only.
// Tokens are cached in memory, keyed by installationID, and refreshed when
// less than tokenRefreshMargin remains to expiry.
func (m *Minter) InstallationToken(ctx context.Context, installationID int64, repo string) (string, error) {
	return m.InstallationTokenForPermissions(ctx, installationID, repo, ContentsWritePermissions)
}

// InstallationTokenForPermissions returns an installation access token scoped
// to one repository and the exact requested permission set. Tokens are cached
// in memory only and the permission fingerprint is part of the cache key.
func (m *Minter) InstallationTokenForPermissions(ctx context.Context, installationID int64, repo string, permissions InstallationPermissions) (string, error) {
	if installationID <= 0 {
		return "", fmt.Errorf("installationID must be a positive integer, got: %d", installationID)
	}
	owner, name, found := strings.Cut(repo, "/")
	if !found || owner == "" || name == "" {
		return "", fmt.Errorf(`repo must be in "owner/name" format, got: %q`, repo)
	}
	permissionsKey, err := validateAndFingerprintPermissions(permissions)
	if err != nil {
		return "", err
	}
	cacheKey := installationTokenCacheKey{
		installationID: installationID,
		repo:           strings.ToLower(repo),
		permissions:    permissionsKey,
	}
	return m.mintInstallationToken(ctx, installationID, cacheKey, installationTokenRequest{
		Repositories: []string{name},
		Permissions:  permissions,
	})
}

// InstallationTokenForRepositoryID returns an installation access token scoped
// to one repository identified by its numeric GitHub repository ID and the exact
// requested permission set.
func (m *Minter) InstallationTokenForRepositoryID(ctx context.Context, installationID, repositoryID int64, permissions InstallationPermissions) (string, error) {
	if installationID <= 0 {
		return "", fmt.Errorf("installationID must be a positive integer, got: %d", installationID)
	}
	if repositoryID <= 0 {
		return "", fmt.Errorf("repositoryID must be a positive integer, got: %d", repositoryID)
	}
	permissionsKey, err := validateAndFingerprintPermissions(permissions)
	if err != nil {
		return "", err
	}
	cacheKey := installationTokenCacheKey{
		installationID: installationID,
		repositoryID:   repositoryID,
		permissions:    permissionsKey,
	}
	return m.mintInstallationToken(ctx, installationID, cacheKey, installationTokenRequest{
		RepositoryIDs: []int64{repositoryID},
		Permissions:   permissions,
	})
}

// RepositoryIDProvider returns a TokenProvider that mints installation tokens
// scoped to one numeric repository ID and permission set.
func (m *Minter) RepositoryIDProvider(installationID, repositoryID int64, permissions InstallationPermissions) TokenProvider {
	return repositoryIDTokenProvider{
		minter:         m,
		installationID: installationID,
		repositoryID:   repositoryID,
		permissions:    permissions,
	}
}

type repositoryIDTokenProvider struct {
	minter         *Minter
	installationID int64
	repositoryID   int64
	permissions    InstallationPermissions
}

func (p repositoryIDTokenProvider) Token(ctx context.Context) (string, error) {
	return p.minter.InstallationTokenForRepositoryID(ctx, p.installationID, p.repositoryID, p.permissions)
}

func (m *Minter) mintInstallationToken(ctx context.Context, installationID int64, cacheKey installationTokenCacheKey, tokenReq installationTokenRequest) (string, error) {
	m.mu.Lock()
	cached, ok := m.cache[cacheKey]
	m.mu.Unlock()
	if ok && m.now().Add(tokenRefreshMargin).Before(cached.expiresAt) {
		return cached.token, nil
	}

	appJWT, err := m.AppJWT()
	if err != nil {
		return "", err
	}

	body, _ := json.Marshal(tokenReq) // plain string/int64 fields always encode

	url := fmt.Sprintf("%s/app/installations/%d/access_tokens", m.apiBaseURL, installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("failed to create installation token request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+appJWT)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to call GitHub installation token endpoint: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("failed to read GitHub installation token response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		// Never log/return token values — the body of an error response has none.
		// Returned as a typed error so callers can distinguish authoritative
		// access loss (401/non-rate-limit-403/404) from rate limits or 5xx.
		trimmedBody := strings.TrimSpace(string(respBody))
		rateLimited, waitAfter := detectTokenRateLimit(resp, trimmedBody, m.now())
		return "", &InstallationTokenError{
			StatusCode:     resp.StatusCode,
			InstallationID: installationID,
			Body:           trimmedBody,
			RateLimited:    rateLimited,
			WaitAfter:      waitAfter,
		}
	}
	var tokenResponse installationTokenResponse
	if err = json.Unmarshal(respBody, &tokenResponse); err != nil {
		return "", fmt.Errorf("failed to parse GitHub installation token response: %w", err)
	}
	if tokenResponse.Token == "" {
		return "", errors.New("GitHub installation token response has an empty token")
	}

	m.mu.Lock()
	m.cache[cacheKey] = cachedInstallationToken{
		token:     tokenResponse.Token,
		expiresAt: tokenResponse.ExpiresAt,
	}
	m.mu.Unlock()
	return tokenResponse.Token, nil
}

func detectTokenRateLimit(resp *http.Response, body string, now time.Time) (bool, time.Duration) {
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusForbidden {
		return false, 0
	}
	lowerBody := strings.ToLower(body)
	retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
	remainingZero := strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0"
	mentionsLimit := strings.Contains(lowerBody, "rate limit") || strings.Contains(lowerBody, "abuse detection")
	if resp.StatusCode == http.StatusForbidden && retryAfter == "" && !remainingZero && !mentionsLimit {
		return false, 0
	}
	return true, parseTokenRateLimitWait(resp, now)
}

func parseTokenRateLimitWait(resp *http.Response, now time.Time) time.Duration {
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
		if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return max(time.Duration(secs)*time.Second, 0)
		}
		if t, err := http.ParseTime(raw); err == nil {
			return max(t.Sub(now), 0)
		}
	}
	if raw := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")); raw != "" {
		if unixSec, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return max(time.Unix(unixSec, 0).Sub(now), 0)
		}
	}
	return time.Minute
}

func validateAndFingerprintPermissions(permissions InstallationPermissions) (string, error) {
	if len(permissions) == 0 {
		return "", errors.New("at least one installation permission is required")
	}
	keys := make([]string, 0, len(permissions))
	for rawName, rawLevel := range permissions {
		name := strings.TrimSpace(rawName)
		level := strings.TrimSpace(rawLevel)
		if name == "" {
			return "", errors.New("installation permission name is required")
		}
		if name != rawName || level != rawLevel {
			return "", fmt.Errorf("installation permission %q must not contain surrounding whitespace", rawName)
		}
		switch level {
		case "read", "write":
		default:
			return "", fmt.Errorf("invalid level %q for installation permission %q", level, name)
		}
		keys = append(keys, name)
	}
	sort.Strings(keys)
	var fingerprint strings.Builder
	for _, name := range keys {
		fingerprint.WriteString(name)
		fingerprint.WriteByte('=')
		fingerprint.WriteString(permissions[name])
		fingerprint.WriteByte(';')
	}
	return fingerprint.String(), nil
}
