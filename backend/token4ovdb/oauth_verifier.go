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
// claimed installation (or repo) — the confused-deputy attempt must be rejected.
// Callers should map this to a forbidden or expired response.
var ErrInstallationNotControlled = errors.New("authenticated user does not control the claimed GitHub App installation")
var ErrRepositorySelectionAmbiguous = errors.New("GitHub callback did not resolve exactly one private repository")
var ErrGitHubRateLimited = errors.New("GitHub API rate limit exceeded")

// UserInstallation is one GitHub App installation visible to the signed-in user.
type UserInstallation struct {
	ID           int64
	AccountLogin string
	AccountType  string
}

// UserRepository is one repository accessible through a GitHub App installation.
type UserRepository struct {
	InstallationID int64
	ID             int64
	FullName       string
	DefaultBranch  string
	OwnerID        int64
	Private        bool
	Archived       bool
	Admin          bool
}

// UserAuthorization holds the GitHub user ID, installations, and repositories
// visible via an OAuth callback code. The user token is used in memory only and
// never returned, stored, or logged.
type UserAuthorization struct {
	GitHubUserID  int64
	Installations []UserInstallation
	Repositories  []UserRepository
}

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
// It returns (nil, nil) when NEITHER credential is set: the host cannot check who
// controls an installation, and callers must refuse the connection. It returns
// (nil, error) only on a PARTIAL config (exactly one of the two set), so the operator
// is told which kind of misconfiguration it is.
func NewInstallationVerifierFromEnv(options ...VerifierOption) (*InstallationVerifier, error) {
	clientID := strings.TrimSpace(os.Getenv(const4ovdb.EnvGitHubOAuthClientID))
	clientSecret := strings.TrimSpace(os.Getenv(const4ovdb.EnvGitHubOAuthClientSecret))
	switch {
	case clientID == "" && clientSecret == "":
		return nil, nil // OAuth not configured: callers must refuse
	case clientID == "" || clientSecret == "":
		return nil, fmt.Errorf("OVDB GitHub OAuth is half-configured: set BOTH %s and %s; trying again will not help until the server operator does",
			const4ovdb.EnvGitHubOAuthClientID, const4ovdb.EnvGitHubOAuthClientSecret)
	}
	return NewInstallationVerifier(clientID, clientSecret, options...)
}

// ClientID returns the public GitHub App OAuth client ID used in authorize URLs.
func (v *InstallationVerifier) ClientID() string {
	return v.clientID
}

// InspectUserAuthorization exchanges code for a short-lived user token in memory,
// reads the GitHub user ID, and lists all installations and their repositories
// across pages. The user token is never returned, stored, or logged.
func (v *InstallationVerifier) InspectUserAuthorization(ctx context.Context, code string) (UserAuthorization, error) {
	if strings.TrimSpace(code) == "" {
		return UserAuthorization{}, errors.New("install authorization code is required")
	}
	userToken, err := v.exchangeCodeForUserToken(ctx, code)
	if err != nil {
		return UserAuthorization{}, err
	}
	userID, err := v.getUserID(ctx, userToken)
	if err != nil {
		return UserAuthorization{}, err
	}

	type rawInstallation struct {
		ID      int64 `json:"id"`
		Account struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"account"`
	}
	var installations []UserInstallation
	err = eachUserItem(ctx, v, userToken, "/user/installations", "installations", func(item rawInstallation) bool {
		installations = append(installations, UserInstallation{
			ID:           item.ID,
			AccountLogin: item.Account.Login,
			AccountType:  item.Account.Type,
		})
		return true
	})
	if err != nil {
		return UserAuthorization{}, err
	}

	var repos []UserRepository
	for _, inst := range installations {
		err = v.eachRepository(ctx, userToken, inst.ID, func(repo userRepository) bool {
			repos = append(repos, UserRepository{
				InstallationID: inst.ID,
				ID:             repo.ID,
				FullName:       repo.FullName,
				DefaultBranch:  repo.DefaultBranch,
				OwnerID:        repo.Owner.ID,
				Private:        repo.Private,
				Archived:       repo.Archived,
				Admin:          repo.Permissions.Admin,
			})
			return true
		})
		if err != nil {
			return UserAuthorization{}, err
		}
	}

	return UserAuthorization{
		GitHubUserID:  userID,
		Installations: installations,
		Repositories:  repos,
	}, nil
}

func (v *InstallationVerifier) getUserID(ctx context.Context, userToken string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.apiBaseURL+"/user", nil)
	if err != nil {
		return 0, fmt.Errorf("failed to build request for /user: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+userToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	var parsed struct {
		ID int64 `json:"id"`
	}
	if err = v.do(req, "user lookup", &parsed); err != nil {
		return 0, err
	}
	if parsed.ID <= 0 {
		return 0, errors.New("GitHub /user response missing user id")
	}
	return parsed.ID, nil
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
	var installationIDs []int64
	err = v.eachInstallation(ctx, token, func(id int64) bool {
		installationIDs = append(installationIDs, id)
		return true
	})
	if err != nil {
		return connection4ovdb.ResolvedRepository{}, err
	}
	var found []connection4ovdb.ResolvedRepository
	for _, id := range installationIDs {
		err = v.eachRepository(ctx, token, id, func(repo userRepository) bool {
			if repo.Private {
				found = append(found, connection4ovdb.ResolvedRepository{InstallationID: id, RepositoryID: repo.ID, Owner: repo.Owner.Login, Name: repo.Name})
			}
			return len(found) < 2
		})
		if err != nil {
			return connection4ovdb.ResolvedRepository{}, err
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

	var parsed struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err = v.do(req, "OAuth token exchange", &parsed); err != nil {
		return "", err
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

// userHasInstallation reports whether the authenticated user can see installationID.
func (v *InstallationVerifier) userHasInstallation(ctx context.Context, userToken string, installationID int64) (has bool, err error) {
	err = v.eachInstallation(ctx, userToken, func(id int64) bool {
		has = id == installationID
		return !has
	})
	return has, err
}

// installationHasRepo reports whether repo ("owner/name", case-insensitive) is among
// the repositories the user can access through installationID.
func (v *InstallationVerifier) installationHasRepo(ctx context.Context, userToken string, installationID int64, repo string) (has bool, err error) {
	want := strings.TrimSpace(repo)
	err = v.eachRepository(ctx, userToken, installationID, func(r userRepository) bool {
		has = strings.EqualFold(r.FullName, want)
		return !has
	})
	return has, err
}

// eachInstallation calls yield with the installations that the user can see,
// until it returns false.
func (v *InstallationVerifier) eachInstallation(ctx context.Context, userToken string, yield func(id int64) bool) error {
	type installation struct {
		ID int64 `json:"id"`
	}
	return eachUserItem(ctx, v, userToken, "/user/installations", "installations", func(i installation) bool { return yield(i.ID) })
}

type userRepository struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	Archived      bool   `json:"archived"`
	Owner         struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	} `json:"owner"`
	Permissions struct {
		Admin bool `json:"admin"`
	} `json:"permissions"`
}

// eachRepository calls yield with the repositories that the user can access
// through the installation, until it returns false.
func (v *InstallationVerifier) eachRepository(ctx context.Context, userToken string, installationID int64, yield func(userRepository) bool) error {
	return eachUserItem(ctx, v, userToken, fmt.Sprintf("/user/installations/%d/repositories", installationID), "repositories", yield)
}

// eachUserItem calls yield with every item of a paginated list, which GitHub
// returns under the given key, until it returns false.
func eachUserItem[T any](ctx context.Context, v *InstallationVerifier, userToken, path, key string, yield func(T) bool) error {
	for page := 1; page <= maxInstallationPages; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s%s?per_page=%d&page=%d", v.apiBaseURL, path, installationsPerPage, page), nil)
		if err != nil {
			return fmt.Errorf("failed to build request for %s: %w", path, err)
		}
		req.Header.Set("Authorization", "Bearer "+userToken)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		var parsed map[string]json.RawMessage
		if err = v.do(req, "user-installations lookup", &parsed); err != nil {
			return err
		}
		var items []T
		if list, ok := parsed[key]; ok {
			if err = json.Unmarshal(list, &items); err != nil {
				return fmt.Errorf("failed to parse GitHub response: %w", err)
			}
		}
		for _, item := range items {
			if !yield(item) {
				return nil
			}
		}
		if len(items) < installationsPerPage {
			return nil // last page
		}
	}
	return nil
}

// do sends the request and decodes the JSON body of a successful response.
func (v *InstallationVerifier) do(req *http.Request, what string, out any) error {
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s request failed: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if isRateLimitedResponse(resp, string(bodyBytes)) {
			return fmt.Errorf("%w: %s (HTTP %d)", ErrGitHubRateLimited, what, resp.StatusCode)
		}
		return fmt.Errorf("GitHub returned HTTP %d for %s", resp.StatusCode, what)
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("failed to parse GitHub response for %s: %w", what, err)
	}
	return nil
}

func isRateLimitedResponse(resp *http.Response, body string) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	lower := strings.ToLower(body)
	return strings.TrimSpace(resp.Header.Get("Retry-After")) != "" ||
		strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "abuse detection")
}
