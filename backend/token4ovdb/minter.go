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
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
)

// TokenProvider supplies a GitHub token per request/refresh. It intentionally
// matches the token-provider seam of dalgo2ingitdb4github (do NOT import that
// module from here) so a Minter's Provider can be plugged into it directly.
type TokenProvider interface {
	Token(ctx context.Context) (token string, err error)
}

const (
	// DefaultGitHubAPIBaseURL is the GitHub REST API root.
	DefaultGitHubAPIBaseURL = "https://api.github.com"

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
	cache map[int64]cachedInstallationToken
}

type cachedInstallationToken struct {
	token     string
	repo      string // the single repo the token was down-scoped to
	expiresAt time.Time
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
		cache:      make(map[int64]cachedInstallationToken),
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

// installationTokenRequest narrows the minted token to a single repo with
// contents-only permission (least privilege at mint time).
type installationTokenRequest struct {
	Repositories []string          `json:"repositories"`
	Permissions  map[string]string `json:"permissions"`
}

type installationTokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// InstallationTokenError is returned by InstallationToken when GitHub rejects the
// mint request with a non-201 status. It carries the HTTP status so callers can
// distinguish an authoritative access failure (the grant is dead) from a
// transient/server error that should not touch the grant. It never carries a
// token value — a GitHub error response body has none.
type InstallationTokenError struct {
	// StatusCode is the HTTP status GitHub returned.
	StatusCode int
	// InstallationID is the installation the mint was attempted for.
	InstallationID int64
	// Body is the (token-free) GitHub error response body, for diagnostics.
	Body string
}

func (e *InstallationTokenError) Error() string {
	return fmt.Sprintf("GitHub installation token endpoint returned status %d for installation %d: %s",
		e.StatusCode, e.InstallationID, e.Body)
}

// IsGrantRevoked reports whether the status means Sneat's access is
// authoritatively gone and the grant should be marked broken: 401 Unauthorized
// (app JWT / installation rejected), 403 Forbidden (installation suspended), or
// 404 Not Found (installation deleted or the repo removed from it). Other codes
// (429, 5xx, network) are transient and must not flip the grant.
func (e *InstallationTokenError) IsGrantRevoked() bool {
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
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
	if installationID <= 0 {
		return "", fmt.Errorf("installationID must be a positive integer, got: %d", installationID)
	}
	owner, name, found := strings.Cut(repo, "/")
	if !found || owner == "" || name == "" {
		return "", fmt.Errorf(`repo must be in "owner/name" format, got: %q`, repo)
	}

	m.mu.Lock()
	cached, ok := m.cache[installationID]
	m.mu.Unlock()
	if ok && cached.repo == repo && m.now().Add(tokenRefreshMargin).Before(cached.expiresAt) {
		return cached.token, nil
	}

	appJWT, err := m.AppJWT()
	if err != nil {
		return "", err
	}

	body, err := json.Marshal(installationTokenRequest{
		Repositories: []string{name},
		Permissions:  map[string]string{"contents": "write"},
	})
	if err != nil {
		return "", fmt.Errorf("failed to marshal installation token request: %w", err)
	}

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
		// Returned as a typed error so the provider can tell an *authoritative*
		// access loss (401/403/404 → mark the grant broken, "lazy failure is
		// authoritative" per Decision 3.3/6) apart from a transient error
		// (5xx / rate limit) that must NOT flip the grant.
		return "", &InstallationTokenError{
			StatusCode:     resp.StatusCode,
			InstallationID: installationID,
			Body:           strings.TrimSpace(string(respBody)),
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
	m.cache[installationID] = cachedInstallationToken{
		token:     tokenResponse.Token,
		repo:      repo,
		expiresAt: tokenResponse.ExpiresAt,
	}
	m.mu.Unlock()
	return tokenResponse.Token, nil
}
