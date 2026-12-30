package token4ovdb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sneat-co/ovdb/backend/const4ovdb"
)

func TestNewInstallationVerifier_errors(t *testing.T) {
	if _, err := NewInstallationVerifier("", "secret"); err == nil {
		t.Error("expected error for empty client id")
	}
	if _, err := NewInstallationVerifier("id", ""); err == nil {
		t.Error("expected error for empty client secret")
	}
	if _, err := NewInstallationVerifier("id", "secret"); err != nil {
		t.Errorf("expected valid verifier, got: %v", err)
	}
}

func TestNewInstallationVerifierFromEnv_unconfiguredAndHalfConfigured(t *testing.T) {
	t.Run("neither set -> no verifier (nil, nil)", func(t *testing.T) {
		t.Setenv(const4ovdb.EnvGitHubOAuthClientID, "")
		t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, "")
		v, err := NewInstallationVerifierFromEnv()
		if err != nil || v != nil {
			t.Fatalf("expected (nil, nil) when unconfigured, got v=%v err=%v", v, err)
		}
	})
	t.Run("only id set -> misconfig error", func(t *testing.T) {
		t.Setenv(const4ovdb.EnvGitHubOAuthClientID, "id")
		t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, "")
		if _, err := NewInstallationVerifierFromEnv(); err == nil {
			t.Fatal("expected error for half-configured OAuth (id only)")
		}
	})
	t.Run("only secret set -> misconfig error", func(t *testing.T) {
		t.Setenv(const4ovdb.EnvGitHubOAuthClientID, "")
		t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, "secret")
		if _, err := NewInstallationVerifierFromEnv(); err == nil {
			t.Fatal("expected error for half-configured OAuth (secret only)")
		}
	})
	t.Run("both set -> verifier", func(t *testing.T) {
		t.Setenv(const4ovdb.EnvGitHubOAuthClientID, "id")
		t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, "secret")
		v, err := NewInstallationVerifierFromEnv()
		if err != nil || v == nil {
			t.Fatalf("expected a verifier when both set, got v=%v err=%v", v, err)
		}
	})
}

// fakeGitHub is a stand-in for GitHub's OAuth + REST endpoints used by the verifier.
type fakeGitHub struct {
	code            string   // the one valid install-callback code
	token           string   // the user-to-server token to hand back
	oauthError      string   // if set, the token exchange returns {"error": ...} with HTTP 200
	installIDs      []int64  // installations the user can see (across pages)
	repos           []string // repos in the (single) installation
	publicRepoCount int      // first N repos are public; the rest are private
	installStatus   int      // override /user/installations status (0 = 200)
}

func newFakeGitHubServer(t *testing.T, fg fakeGitHub) *httptest.Server {
	t.Helper()
	const perPage = installationsPerPage
	mux := http.NewServeMux()

	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if fg.oauthError != "" {
			_, _ = fmt.Fprintf(w, `{"error":%q,"error_description":"bad"}`, fg.oauthError)
			return
		}
		if r.FormValue("code") != fg.code {
			_, _ = fmt.Fprint(w, `{"error":"bad_verification_code"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"bearer"}`, fg.token)
	})

	mux.HandleFunc("/user/installations", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+fg.token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if fg.installStatus != 0 {
			w.WriteHeader(fg.installStatus)
			return
		}
		page := pageParam(r)
		start := (page - 1) * perPage
		var chunk []int64
		if start < len(fg.installIDs) {
			end := start + perPage
			if end > len(fg.installIDs) {
				end = len(fg.installIDs)
			}
			chunk = fg.installIDs[start:end]
		}
		parts := make([]string, len(chunk))
		for i, id := range chunk {
			parts[i] = fmt.Sprintf(`{"id":%d}`, id)
		}
		_, _ = fmt.Fprintf(w, `{"total_count":%d,"installations":[%s]}`, len(fg.installIDs), strings.Join(parts, ","))
	})

	mux.HandleFunc("/user/installations/", func(w http.ResponseWriter, r *http.Request) {
		// .../user/installations/{id}/repositories
		if !strings.HasSuffix(r.URL.Path, "/repositories") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+fg.token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		page := pageParam(r)
		start := (page - 1) * perPage
		var chunk []string
		if start < len(fg.repos) {
			end := start + perPage
			if end > len(fg.repos) {
				end = len(fg.repos)
			}
			chunk = fg.repos[start:end]
		}
		parts := make([]string, len(chunk))
		for i, name := range chunk {
			private := start+i >= fg.publicRepoCount
			parts[i] = fmt.Sprintf(`{"full_name":%q,"id":%d,"name":"data","private":%t,"owner":{"login":"octocat"}}`, name, start+i+1, private)
		}
		_, _ = fmt.Fprintf(w, `{"total_count":%d,"repositories":[%s]}`, len(fg.repos), strings.Join(parts, ","))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestResolveSinglePrivateRepository(t *testing.T) {
	srv := newFakeGitHubServer(t, fakeGitHub{code: "good-code", token: "user-token", installIDs: []int64{42}, repos: []string{"octocat/data"}})
	v := newTestVerifier(t, srv)
	got, err := v.ResolveSinglePrivateRepository(context.Background(), "good-code")
	if err != nil || got.InstallationID != 42 || got.Owner != "octocat" || got.Name != "data" {
		t.Fatalf("resolved=%+v err=%v", got, err)
	}
}
func TestResolveSinglePrivateRepositoryRejectsZeroOrMultiple(t *testing.T) {
	v, _ := NewInstallationVerifier("id", "secret")
	if _, err := v.ResolveSinglePrivateRepository(context.Background(), ""); err == nil {
		t.Fatal("expected empty code error")
	}
	for _, repos := range [][]string{nil, {"octocat/a", "octocat/b"}} {
		srv := newFakeGitHubServer(t, fakeGitHub{code: "good-code", token: "user-token", installIDs: []int64{42}, repos: repos})
		v := newTestVerifier(t, srv)
		if _, err := v.ResolveSinglePrivateRepository(context.Background(), "good-code"); !errors.Is(err, ErrRepositorySelectionAmbiguous) {
			t.Fatalf("repos=%v err=%v", repos, err)
		}
	}
}

func TestResolveSinglePrivateRepositoryPaginatesRepositories(t *testing.T) {
	repos := make([]string, installationsPerPage+1)
	for i := range repos {
		repos[i] = fmt.Sprintf("octocat/repo-%03d", i)
	}
	srv := newFakeGitHubServer(t, fakeGitHub{
		code: "good-code", token: "user-token", installIDs: []int64{42},
		repos: repos, publicRepoCount: installationsPerPage,
	})
	v := newTestVerifier(t, srv)
	got, err := v.ResolveSinglePrivateRepository(context.Background(), "good-code")
	if err != nil || got.InstallationID != 42 || got.RepositoryID != installationsPerPage+1 {
		t.Fatalf("resolved later-page private repository=%+v err=%v", got, err)
	}
}

func pageParam(r *http.Request) int {
	page := 1
	if p := r.URL.Query().Get("page"); p != "" {
		_, _ = fmt.Sscanf(p, "%d", &page)
	}
	if page < 1 {
		page = 1
	}
	return page
}

func newTestVerifier(t *testing.T, srv *httptest.Server) *InstallationVerifier {
	t.Helper()
	v, err := NewInstallationVerifier("client-id", "client-secret",
		WithVerifierOAuthBaseURL(srv.URL),
		WithVerifierAPIBaseURL(srv.URL),
	)
	if err != nil {
		t.Fatalf("NewInstallationVerifier: %v", err)
	}
	return v
}

func TestVerifyUserControlsInstallation(t *testing.T) {
	ctx := context.Background()

	t.Run("happy path: install + repo present", func(t *testing.T) {
		srv := newFakeGitHubServer(t, fakeGitHub{
			code: "good-code", token: "user-token",
			installIDs: []int64{5, 42, 99}, repos: []string{"octocat/data"},
		})
		v := newTestVerifier(t, srv)
		if err := v.VerifyUserControlsInstallation(ctx, "good-code", 42, "octocat/data"); err != nil {
			t.Fatalf("expected success, got: %v", err)
		}
	})

	t.Run("repo match is case-insensitive", func(t *testing.T) {
		srv := newFakeGitHubServer(t, fakeGitHub{
			code: "good-code", token: "user-token",
			installIDs: []int64{42}, repos: []string{"OctoCat/Data"},
		})
		v := newTestVerifier(t, srv)
		if err := v.VerifyUserControlsInstallation(ctx, "good-code", 42, "octocat/data"); err != nil {
			t.Fatalf("expected case-insensitive repo match, got: %v", err)
		}
	})

	t.Run("empty repo skips repo check", func(t *testing.T) {
		srv := newFakeGitHubServer(t, fakeGitHub{
			code: "good-code", token: "user-token", installIDs: []int64{42},
		})
		v := newTestVerifier(t, srv)
		if err := v.VerifyUserControlsInstallation(ctx, "good-code", 42, ""); err != nil {
			t.Fatalf("expected success with no repo check, got: %v", err)
		}
	})

	t.Run("installation not controlled -> ErrInstallationNotControlled", func(t *testing.T) {
		srv := newFakeGitHubServer(t, fakeGitHub{
			code: "good-code", token: "user-token",
			installIDs: []int64{5, 99}, repos: []string{"octocat/data"},
		})
		v := newTestVerifier(t, srv)
		err := v.VerifyUserControlsInstallation(ctx, "good-code", 42, "octocat/data")
		if !errors.Is(err, ErrInstallationNotControlled) {
			t.Fatalf("expected ErrInstallationNotControlled, got: %v", err)
		}
	})

	t.Run("repo not in installation -> ErrInstallationNotControlled", func(t *testing.T) {
		srv := newFakeGitHubServer(t, fakeGitHub{
			code: "good-code", token: "user-token",
			installIDs: []int64{42}, repos: []string{"octocat/other"},
		})
		v := newTestVerifier(t, srv)
		err := v.VerifyUserControlsInstallation(ctx, "good-code", 42, "octocat/data")
		if !errors.Is(err, ErrInstallationNotControlled) {
			t.Fatalf("expected ErrInstallationNotControlled for wrong repo, got: %v", err)
		}
	})

	t.Run("bad/expired code -> ErrInstallationNotControlled", func(t *testing.T) {
		srv := newFakeGitHubServer(t, fakeGitHub{
			code: "good-code", token: "user-token", installIDs: []int64{42},
		})
		v := newTestVerifier(t, srv)
		err := v.VerifyUserControlsInstallation(ctx, "WRONG-code", 42, "")
		if !errors.Is(err, ErrInstallationNotControlled) {
			t.Fatalf("expected ErrInstallationNotControlled for bad code, got: %v", err)
		}
	})

	t.Run("oauth error body -> ErrInstallationNotControlled", func(t *testing.T) {
		srv := newFakeGitHubServer(t, fakeGitHub{
			code: "good-code", token: "user-token", oauthError: "application_suspended", installIDs: []int64{42},
		})
		v := newTestVerifier(t, srv)
		err := v.VerifyUserControlsInstallation(ctx, "good-code", 42, "")
		if !errors.Is(err, ErrInstallationNotControlled) {
			t.Fatalf("expected ErrInstallationNotControlled for oauth error, got: %v", err)
		}
	})

	t.Run("empty code rejected before any call", func(t *testing.T) {
		v := newTestVerifier(t, newFakeGitHubServer(t, fakeGitHub{}))
		if err := v.VerifyUserControlsInstallation(ctx, "  ", 42, ""); err == nil {
			t.Fatal("expected error for empty code")
		}
	})

	t.Run("non-positive installationID rejected", func(t *testing.T) {
		v := newTestVerifier(t, newFakeGitHubServer(t, fakeGitHub{}))
		if err := v.VerifyUserControlsInstallation(ctx, "good-code", 0, ""); err == nil {
			t.Fatal("expected error for installationID 0")
		}
	})

	t.Run("installation found on a later page (pagination)", func(t *testing.T) {
		ids := make([]int64, installationsPerPage+3) // spans two pages
		for i := range ids {
			ids[i] = int64(1000 + i)
		}
		target := ids[installationsPerPage+1] // on page 2
		srv := newFakeGitHubServer(t, fakeGitHub{code: "good-code", token: "user-token", installIDs: ids})
		v := newTestVerifier(t, srv)
		if err := v.VerifyUserControlsInstallation(ctx, "good-code", target, ""); err != nil {
			t.Fatalf("expected to find installation on page 2, got: %v", err)
		}
	})

	t.Run("API error surfaces (not a silent pass)", func(t *testing.T) {
		srv := newFakeGitHubServer(t, fakeGitHub{
			code: "good-code", token: "user-token", installStatus: http.StatusInternalServerError,
		})
		v := newTestVerifier(t, srv)
		err := v.VerifyUserControlsInstallation(ctx, "good-code", 42, "")
		if err == nil || errors.Is(err, ErrInstallationNotControlled) {
			t.Fatalf("expected a transient (non-not-controlled) error, got: %v", err)
		}
	})
}

type verifierRoundTripFunc func(*http.Request) (*http.Response, error)

func (f verifierRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newInMemoryVerifier(t *testing.T, handler http.Handler) *InstallationVerifier {
	t.Helper()
	client := &http.Client{
		Transport: verifierRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			resp := rec.Result()
			resp.Request = r
			return resp, nil
		}),
	}
	v, err := NewInstallationVerifier("client-id", "client-secret",
		WithVerifierOAuthBaseURL("https://github.test"),
		WithVerifierAPIBaseURL("https://api.github.test"),
		WithVerifierHTTPClient(client),
	)
	if err != nil {
		t.Fatalf("NewInstallationVerifier: %v", err)
	}
	return v
}

func TestInspectUserAuthorization(t *testing.T) {
	const secretToken = "ghu_secret_never_leak_12345"

	t.Run("happy_path_multiple_installations_and_pages", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"bearer"}`, secretToken)
		})
		mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+secretToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprint(w, `{"id":9001,"login":"alice"}`)
		})
		mux.HandleFunc("/user/installations", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+secretToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprint(w, `{"installations":[`+
				`{"id":10,"account":{"login":"alice","type":"User"}},`+
				`{"id":20,"account":{"login":"acme","type":"Organization"}}`+
				`]}`)
		})
		mux.HandleFunc("/user/installations/10/repositories", func(w http.ResponseWriter, r *http.Request) {
			page := pageParam(r)
			if page == 1 {
				parts := make([]string, installationsPerPage)
				for i := range parts {
					parts[i] = fmt.Sprintf(`{"id":%d,"full_name":"alice/r%d","private":true,"archived":false,"default_branch":"main","owner":{"id":9001,"login":"alice"},"permissions":{"admin":true}}`, 100+i, i)
				}
				_, _ = fmt.Fprintf(w, `{"repositories":[%s]}`, strings.Join(parts, ","))
				return
			}
			_, _ = fmt.Fprint(w, `{"repositories":[`+
				`{"id":201,"full_name":"alice/public","private":false,"archived":false,"default_branch":"main","owner":{"id":9001,"login":"alice"},"permissions":{"admin":true}},`+
				`{"id":202,"full_name":"alice/arch","private":true,"archived":true,"default_branch":"main","owner":{"id":9001,"login":"alice"},"permissions":{"admin":true}}`+
				`]}`)
		})
		mux.HandleFunc("/user/installations/20/repositories", func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, `{"repositories":[`+
				`{"id":301,"full_name":"acme/readonly","private":true,"archived":false,"default_branch":"trunk","owner":{"id":8001,"login":"acme"},"permissions":{"admin":false,"pull":true}}`+
				`]}`)
		})

		v := newInMemoryVerifier(t, mux)
		if v.ClientID() != "client-id" {
			t.Fatalf("ClientID() = %q, want client-id", v.ClientID())
		}
		got, err := v.InspectUserAuthorization(context.Background(), "good-code")
		if err != nil {
			t.Fatalf("InspectUserAuthorization: %v", err)
		}
		if got.GitHubUserID != 9001 {
			t.Fatalf("GitHubUserID = %d, want 9001", got.GitHubUserID)
		}
		if len(got.Installations) != 2 || got.Installations[0].AccountLogin != "alice" || got.Installations[1].AccountType != "Organization" {
			t.Fatalf("Installations = %+v", got.Installations)
		}
		if len(got.Repositories) != installationsPerPage+3 {
			t.Fatalf("Repositories len = %d, want %d", len(got.Repositories), installationsPerPage+3)
		}
		last := got.Repositories[len(got.Repositories)-1]
		if last.InstallationID != 20 || last.ID != 301 || last.OwnerID != 8001 || last.DefaultBranch != "trunk" || last.Admin {
			t.Fatalf("last repo = %+v", last)
		}
	})

	t.Run("errors_and_rate_limits_never_leak_token", func(t *testing.T) {
		v, _ := NewInstallationVerifier("client-id", "client-secret")
		if _, err := v.InspectUserAuthorization(context.Background(), "  "); err == nil {
			t.Fatal("expected error for blank code")
		}

		tokClient := &http.Client{
			Transport: verifierRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				_, _ = fmt.Fprintf(rec, `{"access_token":%q}`, secretToken)
				resp := rec.Result()
				resp.Request = r
				return resp, nil
			}),
		}
		vBadURL, _ := NewInstallationVerifier("id", "sec",
			WithVerifierOAuthBaseURL("https://github.test"),
			WithVerifierAPIBaseURL("http://[::1]:namedport"),
			WithVerifierHTTPClient(tokClient),
		)
		if _, err := vBadURL.InspectUserAuthorization(context.Background(), "c"); err == nil || strings.Contains(err.Error(), secretToken) {
			t.Fatalf("bad url err = %v", err)
		}

		cases := []struct {
			name        string
			userStatus  int
			userHeaders map[string]string
			userBody    string
			instStatus  int
			repoStatus  int
			oauthBody   string
			wantErr     error
		}{
			{name: "oauth_rejected", oauthBody: `{"error":"bad_verification_code"}`, wantErr: ErrInstallationNotControlled},
			{name: "user_429", userStatus: http.StatusTooManyRequests, userBody: `{"message":"slow down"}`, wantErr: ErrGitHubRateLimited},
			{name: "user_403_ratelimit", userStatus: http.StatusForbidden, userHeaders: map[string]string{"X-RateLimit-Remaining": "0"}, userBody: `{"message":"API rate limit exceeded"}`, wantErr: ErrGitHubRateLimited},
			{name: "user_403_plain", userStatus: http.StatusForbidden, userBody: `{"message":"forbidden"}`},
			{name: "user_zero_id", userStatus: http.StatusOK, userBody: `{"id":0}`},
			{name: "installations_500", userStatus: http.StatusOK, userBody: `{"id":1}`, instStatus: http.StatusInternalServerError},
			{name: "repos_500", userStatus: http.StatusOK, userBody: `{"id":1}`, instStatus: http.StatusOK, repoStatus: http.StatusInternalServerError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mux := http.NewServeMux()
				mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
					if tc.oauthBody != "" {
						_, _ = w.Write([]byte(tc.oauthBody))
						return
					}
					_, _ = fmt.Fprintf(w, `{"access_token":%q}`, secretToken)
				})
				mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
					for k, val := range tc.userHeaders {
						w.Header().Set(k, val)
					}
					w.WriteHeader(tc.userStatus)
					_, _ = w.Write([]byte(tc.userBody))
				})
				mux.HandleFunc("/user/installations", func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.instStatus)
					if tc.instStatus == http.StatusOK {
						_, _ = w.Write([]byte(`{"installations":[{"id":10,"account":{"login":"alice","type":"User"}}]}`))
					}
				})
				mux.HandleFunc("/user/installations/10/repositories", func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.repoStatus)
				})
				vv := newInMemoryVerifier(t, mux)
				_, err := vv.InspectUserAuthorization(context.Background(), "code")
				if err == nil {
					t.Fatal("expected error")
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), secretToken) {
					t.Fatalf("error leaked user token: %v", err)
				}
			})
		}
	})
}
