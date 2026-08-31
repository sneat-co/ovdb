package token4ovdb

// oauth_verifier.go implements the anti-confused-deputy binding check of
// "Decision 2 — Grant model" in
// backstage/docs/roadmaps/ovdb-access-tokens-grants.md:
//
//	on the install callback, the backend must prove the caller actually controls
//	the installation before writing the grant — exchange the callback's OAuth code
//	for a user-to-server token and check GET /user/installations
//	(+ /user/installations/{id}/repositories) contains the claimed installationID
//	and repo. Never trust a client-supplied installation ID alone, or user A could
//	bind their space to user B's installation.
//
// This is separate from token4ovdb's app-JWT minting: minting authenticates AS THE
// APP (app id + private key); this check authenticates AS THE USER (OAuth client
// id/secret + the install-callback code). It holds no long-lived user token — the
// user-to-server token is used once, in-memory, then discarded.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
)

const (
	// DefaultGitHubOAuthBaseURL is the host serving the OAuth token exchange
	// (distinct from the REST API host).
	DefaultGitHubOAuthBaseURL = "https://github.com"

	// installationsPerPage is the page size when listing the user's installations
	// and their repositories (GitHub's maximum).
	installationsPerPage = 100

	// maxInstallationPages caps pagination so a hostile or buggy response can't
	// loop forever. 100 pages × 100 = 10k installations/repos, far beyond any real user.
	maxInstallationPages = 100
)

// ErrInstallationNotControlled means the authenticated user does not control the
// claimed installation (or repo) — the confused-deputy attempt SetGitHubGrant must
// reject. Callers should map this to a forbidden response.
var ErrInstallationNotControlled = errors.New("authenticated user does not control the claimed GitHub App installation")
var ErrRepositorySelectionAmbiguous = errors.New("GitHub callback did not resolve exactly one private repository")

// InstallationVerifier proves that the user who authorized via an install-callback
// OAuth code controls a given installation (and, when asked, a given repo).
type InstallationVerifier struct {
	clientID     string
	clientSecret string

	// seams for testing
	oauthBaseURL string // token exchange host, default https://github.com
	apiBaseURL   string // REST API host, default https://api.github.com
	httpClient   *http.Client
}

// VerifierOption customizes an InstallationVerifier (mostly for tests).
type VerifierOption func(v *InstallationVerifier)

// WithVerifierOAuthBaseURL overrides the OAuth token-exchange base URL.
func WithVerifierOAuthBaseURL(baseURL string) VerifierOption {
	return func(v *InstallationVerifier) { v.oauthBaseURL = strings.TrimSuffix(baseURL, "/") }
}

// WithVerifierAPIBaseURL overrides the GitHub REST API base URL.
func WithVerifierAPIBaseURL(baseURL string) VerifierOption {
	return func(v *InstallationVerifier) { v.apiBaseURL = strings.TrimSuffix(baseURL, "/") }
}

// WithVerifierHTTPClient overrides the HTTP client used to call GitHub.
func WithVerifierHTTPClient(client *http.Client) VerifierOption {
	return func(v *InstallationVerifier) { v.httpClient = client }
}

// NewInstallationVerifier creates a verifier from an OAuth client id + secret.
func NewInstallationVerifier(clientID, clientSecret string, options ...VerifierOption) (*InstallationVerifier, error) {
	if strings.TrimSpace(clientID) == "" {
		return nil, errors.New("GitHub App OAuth client id is required")
	}
	if strings.TrimSpace(clientSecret) == "" {
		return nil, errors.New("GitHub App OAuth client secret is required")
	}
	v := &InstallationVerifier{
		clientID:     clientID,
		clientSecret: clientSecret,
		oauthBaseURL: DefaultGitHubOAuthBaseURL,
		apiBaseURL:   DefaultGitHubAPIBaseURL,
		httpClient:   http.DefaultClient,
	}
	for _, o := range options {
		o(v)
	}
	return v, nil
}

// NewInstallationVerifierFromEnv builds a verifier from OVDB_GITHUB_OAUTH_CLIENT_ID
// and OVDB_GITHUB_OAUTH_CLIENT_SECRET.
//
// It returns (nil, nil) when NEITHER credential is set, so callers can treat the
// confused-deputy check as dormant-until-configured. It returns (nil, error) only on
// a PARTIAL config (exactly one of the two set) — a misconfiguration that must not be
// silently treated as "off", since that would look like the check is dormant when the
// owner intended it on.
func NewInstallationVerifierFromEnv(options ...VerifierOption) (*InstallationVerifier, error) {
	clientID := strings.TrimSpace(os.Getenv(const4ovdb.EnvGitHubOAuthClientID))
	clientSecret := strings.TrimSpace(os.Getenv(const4ovdb.EnvGitHubOAuthClientSecret))
	switch {
	case clientID == "" && clientSecret == "":
		return nil, nil // dormant: OAuth not configured yet
	case clientID == "" || clientSecret == "":
		return nil, fmt.Errorf("OVDB GitHub OAuth is half-configured: set BOTH %s and %s (or neither)",
			const4ovdb.EnvGitHubOAuthClientID, const4ovdb.EnvGitHubOAuthClientSecret)
	}
	return NewInstallationVerifier(clientID, clientSecret, options...)
}

// VerifyUserControlsInstallation exchanges the install-callback OAuth code for a
// user-to-server token and verifies that GET /user/installations contains
// installationID and — when repo != "" — that installation's repositories contain
// repo (case-insensitive "owner/name"). Returns nil on success; wraps
// ErrInstallationNotControlled when the user provably does not control the target.
func (v *InstallationVerifier) VerifyUserControlsInstallation(ctx context.Context, code string, installationID int64, repo string) error {
	if strings.TrimSpace(code) == "" {
		return errors.New("install authorization code is required")
	}
	if installationID <= 0 {
		return fmt.Errorf("installationID must be a positive integer, got: %d", installationID)
	}

	userToken, err := v.exchangeCodeForUserToken(ctx, code)
	if err != nil {
		return err
	}

	ok, err := v.userHasInstallation(ctx, userToken, installationID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: installation %d", ErrInstallationNotControlled, installationID)
	}

	if strings.TrimSpace(repo) != "" {
		hasRepo, rErr := v.installationHasRepo(ctx, userToken, installationID, repo)
		if rErr != nil {
			return rErr
		}
		if !hasRepo {
			return fmt.Errorf("%w: repo %q not in installation %d", ErrInstallationNotControlled, repo, installationID)
		}
	}
	return nil
}

// ResolveSinglePrivateRepository exchanges the callback code and resolves the
// only private repository visible to this GitHub App installation set. Neither
// the installation nor repository identity is accepted from the browser.
func (v *InstallationVerifier) ResolveSinglePrivateRepository(ctx context.Context, code string) (connection4ovdb.ResolvedRepository, error) {
	if strings.TrimSpace(code) == "" {
		return connection4ovdb.ResolvedRepository{}, errors.New("install authorization code is required")
	}
	token, err := v.exchangeCodeForUserToken(ctx, code)
	if err != nil {
		return connection4ovdb.ResolvedRepository{}, err
	}
	var found []connection4ovdb.ResolvedRepository
	for page := 1; page <= maxInstallationPages; page++ {
		var payload struct {
			Installations []struct {
				ID int64 `json:"id"`
			} `json:"installations"`
		}
		if err := v.getJSON(ctx, fmt.Sprintf("%s/user/installations?per_page=%d&page=%d", v.apiBaseURL, installationsPerPage, page), token, &payload); err != nil {
			return connection4ovdb.ResolvedRepository{}, err
		}
		if len(payload.Installations) == 0 {
			break
		}
		for _, inst := range payload.Installations {
			for repoPage := 1; repoPage <= maxInstallationPages; repoPage++ {
				var repos struct {
					Repositories []struct {
						ID      int64  `json:"id"`
						Name    string `json:"name"`
						Private bool   `json:"private"`
						Owner   struct {
							Login string `json:"login"`
						} `json:"owner"`
					} `json:"repositories"`
				}
				if err := v.getJSON(ctx, fmt.Sprintf("%s/user/installations/%d/repositories?per_page=%d&page=%d", v.apiBaseURL, inst.ID, installationsPerPage, repoPage), token, &repos); err != nil {
					return connection4ovdb.ResolvedRepository{}, err
				}
				for _, repo := range repos.Repositories {
					if repo.Private {
						found = append(found, connection4ovdb.ResolvedRepository{InstallationID: inst.ID, RepositoryID: repo.ID, Owner: repo.Owner.Login, Name: repo.Name})
					}
				}
				if len(repos.Repositories) < installationsPerPage {
					break
				}
			}
		}
		if len(payload.Installations) < installationsPerPage {
			break
		}
	}
	if len(found) != 1 {
		return connection4ovdb.ResolvedRepository{}, ErrRepositorySelectionAmbiguous
	}
	return found[0], nil
}

// exchangeCodeForUserToken swaps the install-callback code for a user-to-server
// access token. The token is returned to the caller for immediate one-shot use and
// is never persisted.
func (v *InstallationVerifier) exchangeCodeForUserToken(ctx context.Context, code string) (string, error) {
	form := url.Values{
		"client_id":     {v.clientID},
		"client_secret": {v.clientSecret},
		"code":          {code},
	}
	endpoint := v.oauthBaseURL + "/login/oauth/access_token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("failed to build OAuth token-exchange request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := v.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("OAuth token-exchange request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("OAuth token exchange returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		AccessToken      string `json:"access_token"`
		TokenType        string `json:"token_type"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err = json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("failed to parse OAuth token-exchange response: %w", err)
	}
	// GitHub returns HTTP 200 with an {error} body for a bad/expired/reused code.
	if parsed.Error != "" {
		return "", fmt.Errorf("%w: OAuth code rejected (%s)", ErrInstallationNotControlled, parsed.Error)
	}
	if parsed.AccessToken == "" {
		return "", errors.New("OAuth token exchange returned an empty access token")
	}
	return parsed.AccessToken, nil
}

// userHasInstallation reports whether the authenticated user can see installationID
// among GET /user/installations (paginated).
func (v *InstallationVerifier) userHasInstallation(ctx context.Context, userToken string, installationID int64) (bool, error) {
	for page := 1; page <= maxInstallationPages; page++ {
		endpoint := fmt.Sprintf("%s/user/installations?per_page=%d&page=%d", v.apiBaseURL, installationsPerPage, page)
		var parsed struct {
			TotalCount    int `json:"total_count"`
			Installations []struct {
				ID int64 `json:"id"`
			} `json:"installations"`
		}
		if err := v.getJSON(ctx, endpoint, userToken, &parsed); err != nil {
			return false, err
		}
		for _, inst := range parsed.Installations {
			if inst.ID == installationID {
				return true, nil
			}
		}
		if len(parsed.Installations) < installationsPerPage {
			break // last page
		}
	}
	return false, nil
}

// installationHasRepo reports whether repo ("owner/name", case-insensitive) is among
// the repositories the user can access through installationID.
func (v *InstallationVerifier) installationHasRepo(ctx context.Context, userToken string, installationID int64, repo string) (bool, error) {
	want := strings.ToLower(strings.TrimSpace(repo))
	for page := 1; page <= maxInstallationPages; page++ {
		endpoint := fmt.Sprintf("%s/user/installations/%d/repositories?per_page=%d&page=%d",
			v.apiBaseURL, installationID, installationsPerPage, page)
		var parsed struct {
			TotalCount   int `json:"total_count"`
			Repositories []struct {
				FullName string `json:"full_name"`
			} `json:"repositories"`
		}
		if err := v.getJSON(ctx, endpoint, userToken, &parsed); err != nil {
			return false, err
		}
		for _, r := range parsed.Repositories {
			if strings.ToLower(r.FullName) == want {
				return true, nil
			}
		}
		if len(parsed.Repositories) < installationsPerPage {
			break
		}
	}
	return false, nil
}

// getJSON performs an authenticated GET as the user and decodes the JSON body.
func (v *InstallationVerifier) getJSON(ctx context.Context, endpoint, userToken string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to build request for %s: %w", endpoint, err)
	}
	req.Header.Set("Authorization", "Bearer "+userToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := v.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request to %s failed: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub returned HTTP %d for user-installations lookup", resp.StatusCode)
	}
	if err = json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("failed to parse GitHub response: %w", err)
	}
	return nil
}
