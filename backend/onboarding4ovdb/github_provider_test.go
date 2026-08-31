package onboarding4ovdb

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
)

type recordingMinter struct {
	permissions token4ovdb.InstallationPermissions
}

func TestGitHubProviderValidation(t *testing.T) {
	if _, err := NewGitHubProvider(nil, nil, ""); err == nil {
		t.Fatal("expected nil installation token minter to fail")
	}
	if got := (&ManagedPathConflictError{Path: ".ingitdb/settings.yaml"}).Error(); !strings.Contains(got, ".ingitdb/settings.yaml") {
		t.Fatalf("conflict error does not identify path: %q", got)
	}
	provider, err := NewGitHubProvider(new(recordingMinter), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.InspectRepository(context.Background(), 0, "octo", "vault"); err == nil {
		t.Fatal("expected invalid repository inspection request to fail")
	}
	branch, err := OnboardingBranch("Conn-1")
	if err != nil || branch != "openvaultdb/onboard-conn-1" {
		t.Fatalf("unexpected onboarding branch %q: %v", branch, err)
	}
	if _, err = OnboardingBranch("invalid/connection"); err == nil {
		t.Fatal("expected unsafe connection id to fail")
	}
	valid := OpenRequest{
		ConnectionID: "conn-1", Branch: "openvaultdb/onboard-conn-1", InstallationID: 42,
		Owner: "octo", Repository: "vault", InGitDBCLIVersion: InGitDBCLIVersion,
	}
	if err = valid.validate(); err != nil {
		t.Fatalf("valid open request: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*OpenRequest)
	}{
		{name: "connection", mutate: func(r *OpenRequest) { r.ConnectionID = "bad/id" }},
		{name: "installation", mutate: func(r *OpenRequest) { r.InstallationID = 0 }},
		{name: "branch", mutate: func(r *OpenRequest) { r.Branch = "other" }},
		{name: "owner", mutate: func(r *OpenRequest) { r.Owner = "" }},
		{name: "owner path", mutate: func(r *OpenRequest) { r.Owner = "octo/team" }},
		{name: "repository", mutate: func(r *OpenRequest) { r.Repository = "" }},
		{name: "repository path", mutate: func(r *OpenRequest) { r.Repository = "team/vault" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := valid
			test.mutate(&request)
			if err := request.validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestStatusRequestValidation(t *testing.T) {
	valid := StatusRequest{
		InstallationID: 42, Owner: "octo", Repository: "vault", ExpectedRepositoryID: 99,
		DefaultBranch: "main", Branch: "openvaultdb/onboard-conn-1", InGitDBCLIVersion: InGitDBCLIVersion,
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid status request: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*StatusRequest)
	}{
		{name: "installation", mutate: func(r *StatusRequest) { r.InstallationID = 0 }},
		{name: "repository id", mutate: func(r *StatusRequest) { r.ExpectedRepositoryID = 0 }},
		{name: "owner", mutate: func(r *StatusRequest) { r.Owner = "octo/team" }},
		{name: "repository", mutate: func(r *StatusRequest) { r.Repository = "" }},
		{name: "default branch", mutate: func(r *StatusRequest) { r.DefaultBranch = "" }},
		{name: "onboarding branch", mutate: func(r *StatusRequest) { r.Branch = "" }},
		{name: "pull request", mutate: func(r *StatusRequest) { r.PRNumber = -1 }},
		{name: "CLI version", mutate: func(r *StatusRequest) { r.InGitDBCLIVersion = "latest" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := valid
			test.mutate(&request)
			if err := request.validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestGitHubProviderRejectsInvalidRepositoryState(t *testing.T) {
	tests := []struct {
		name           string
		repositoryJSON string
		refStatus      int
		refJSON        string
		wantErr        error
	}{
		{name: "public", repositoryJSON: `{"id":99,"name":"vault","private":false,"default_branch":"main","owner":{"login":"octo"}}`, wantErr: ErrRepositoryMustBePrivate},
		{name: "incomplete identity", repositoryJSON: `{"id":0,"name":"vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`},
		{name: "missing default head", repositoryJSON: `{"id":99,"name":"vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`, refStatus: http.StatusNotFound, wantErr: ErrRepositoryIsEmpty},
		{name: "empty default head", repositoryJSON: `{"id":99,"name":"vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`, refJSON: `{"object":{}}`, wantErr: ErrRepositoryIsEmpty},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/repos/octo/vault", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, test.repositoryJSON)
			})
			mux.HandleFunc("/repos/octo/vault/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
				if test.refStatus != 0 {
					w.WriteHeader(test.refStatus)
					_, _ = fmt.Fprint(w, `{"message":"missing"}`)
					return
				}
				_, _ = fmt.Fprint(w, test.refJSON)
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			provider, err := NewGitHubProvider(new(recordingMinter), server.Client(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, err = provider.InspectRepository(context.Background(), 42, "octo", "vault")
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("expected %v, got %v", test.wantErr, err)
				}
			} else if err == nil {
				t.Fatal("expected incomplete repository state to fail")
			}
		})
	}
}

func TestObserveValidationCheckStates(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantState  connection4ovdb.OnboardingState
		wantCheck  connection4ovdb.CheckConclusion
		wantErr    bool
	}{
		{name: "API error", statusCode: http.StatusInternalServerError, body: `{"message":"unavailable"}`, wantState: connection4ovdb.OnboardingValidating, wantErr: true},
		{name: "no run", body: `{"total_count":0,"check_runs":[]}`, wantState: connection4ovdb.OnboardingValidating},
		{name: "in progress", body: `{"total_count":1,"check_runs":[{"status":"in_progress"}]}`, wantState: connection4ovdb.OnboardingValidating},
		{name: "failure", body: `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"failure"}]}`, wantState: connection4ovdb.OnboardingChecksFailed, wantCheck: connection4ovdb.CheckFailure},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/repos/octo/vault/commits/head-sha/check-runs", func(w http.ResponseWriter, _ *http.Request) {
				if test.statusCode != 0 {
					w.WriteHeader(test.statusCode)
				}
				_, _ = fmt.Fprint(w, test.body)
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			provider, err := NewGitHubProvider(new(recordingMinter), server.Client(), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			client, err := provider.client("installation-secret")
			if err != nil {
				t.Fatal(err)
			}
			check, state, err := observeValidationCheck(context.Background(), client, "octo", "vault", "head-sha", false)
			if (err != nil) != test.wantErr || state != test.wantState || check != test.wantCheck {
				t.Fatalf("check=%q state=%q err=%v", check, state, err)
			}
		})
	}
}

func TestGitHubProviderInspectRepositoryUsesContentsRead(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/octo/vault", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"id":99,"name":"vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"object":{"sha":"base-sha"}}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	minter := new(recordingMinter)
	provider, err := NewGitHubProvider(minter, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := provider.InspectRepository(context.Background(), 42, "octo", "vault")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.RepositoryID != 99 || receipt.BaseHeadSHA != "base-sha" {
		t.Fatalf("unexpected repository receipt: %+v", receipt)
	}
	if minter.permissions["metadata"] != "read" || minter.permissions["contents"] != "read" || len(minter.permissions) != 2 {
		t.Fatalf("unexpected repository inspection permissions: %v", minter.permissions)
	}
}

func (m *recordingMinter) InstallationTokenForPermissions(_ context.Context, installationID int64, repo string, permissions token4ovdb.InstallationPermissions) (string, error) {
	if installationID != 42 || repo != "octo/vault" {
		return "", fmt.Errorf("unexpected token scope %d %s", installationID, repo)
	}
	m.permissions = permissions
	return "installation-secret", nil
}

func TestGitHubProviderOpenPullRequest(t *testing.T) {
	profile, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	defaultRefReads := 0
	mutations := make([]string, 0, 4)
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/octo/vault", func(w http.ResponseWriter, r *http.Request) {
		assertInstallationAuth(t, r)
		_, _ = fmt.Fprint(w, `{"id":99,"name":"vault","full_name":"octo/vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/ref/heads/main", func(w http.ResponseWriter, r *http.Request) {
		assertInstallationAuth(t, r)
		defaultRefReads++
		_, _ = fmt.Fprint(w, `{"ref":"refs/heads/main","object":{"type":"commit","sha":"base-sha"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/ref/heads/openvaultdb/onboard-conn-1", func(w http.ResponseWriter, _ *http.Request) {
		writeNotFound(w)
	})
	mux.HandleFunc("/repos/octo/vault/contents/", func(w http.ResponseWriter, _ *http.Request) {
		writeNotFound(w)
	})
	mux.HandleFunc("/repos/octo/vault/git/commits/base-sha", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"sha":"base-sha","tree":{"sha":"base-tree"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/trees", func(w http.ResponseWriter, r *http.Request) {
		mutations = append(mutations, "tree")
		var body struct {
			BaseTree string `json:"base_tree"`
			Tree     []struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			} `json:"tree"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.BaseTree != "base-tree" || len(body.Tree) != len(profile) {
			t.Fatalf("unexpected tree request: %+v", body)
		}
		gotPaths := make([]string, 0, len(body.Tree))
		for _, entry := range body.Tree {
			if strings.HasPrefix(entry.Path, "sneat/spaces/") {
				t.Fatalf("onboarding mutation contains Space data %q", entry.Path)
			}
			gotPaths = append(gotPaths, entry.Path)
		}
		sort.Strings(gotPaths)
		for i, expected := range profile {
			if gotPaths[i] != expected.Path {
				t.Fatalf("managed paths = %v, want profile path %q", gotPaths, expected.Path)
			}
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"sha":"profile-tree"}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/commits", func(w http.ResponseWriter, r *http.Request) {
		mutations = append(mutations, "commit")
		var body struct {
			Parents []string `json:"parents"`
			Tree    string   `json:"tree"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Parents) != 1 || body.Parents[0] != "base-sha" || body.Tree != "profile-tree" {
			t.Fatalf("commit is not based on exact head: %+v", body)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"sha":"onboarding-sha"}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/refs", func(w http.ResponseWriter, r *http.Request) {
		mutations = append(mutations, "ref")
		var body struct{ Ref, SHA string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Ref != "refs/heads/openvaultdb/onboard-conn-1" || body.SHA != "onboarding-sha" {
			t.Fatalf("unexpected ref: %+v", body)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"ref":"refs/heads/openvaultdb/onboard-conn-1","object":{"sha":"onboarding-sha"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/pulls", func(w http.ResponseWriter, r *http.Request) {
		mutations = append(mutations, "pull")
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["base"] != "main" || body["head"] != "openvaultdb/onboard-conn-1" || body["draft"] != false {
			t.Fatalf("unexpected pull request: %+v", body)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"number":7,"html_url":"https://github.test/octo/vault/pull/7"}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	minter := new(recordingMinter)
	provider, err := NewGitHubProvider(minter, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}

	result, err := provider.OpenPullRequest(context.Background(), OpenRequest{
		ConnectionID: "conn-1", Branch: "openvaultdb/onboard-conn-1", InstallationID: 42,
		Owner: "octo", Repository: "vault", InGitDBCLIVersion: InGitDBCLIVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.RepositoryID != 99 || result.BaseHeadSHA != "base-sha" || result.HeadSHA != "onboarding-sha" || result.PRNumber != 7 {
		t.Fatalf("unexpected receipt: %+v", result)
	}
	if defaultRefReads != 2 {
		t.Fatalf("default branch reads = %d, want pre-mutation and pre-publish reads", defaultRefReads)
	}
	if strings.Join(mutations, ",") != "tree,commit,ref,pull" {
		t.Fatalf("mutation order = %v", mutations)
	}
	if minter.permissions["contents"] != "write" || minter.permissions["pull_requests"] != "write" || minter.permissions["workflows"] != "write" {
		t.Fatalf("unexpected onboarding permissions: %v", minter.permissions)
	}
}

func TestFindMissingManagedFilesRejectsConflict(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/octo/vault/contents/.ingitdb/settings.yaml", func(w http.ResponseWriter, _ *http.Request) {
		encoded := base64.StdEncoding.EncodeToString([]byte("incompatible: true\n"))
		_, _ = fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`, encoded)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	provider, err := NewGitHubProvider(new(recordingMinter), server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := provider.client("installation-secret")
	if err != nil {
		t.Fatal(err)
	}
	_, err = findMissingManagedFiles(context.Background(), client, "octo", "vault", "base", []ManagedFile{{Path: ".ingitdb/settings.yaml", Content: "{}\n"}})
	var conflict *ManagedPathConflictError
	if !errors.As(err, &conflict) || conflict.Path != ".ingitdb/settings.yaml" {
		t.Fatalf("expected typed managed-path conflict, got %v", err)
	}
}

func TestGitHubProviderRecoversBranchWhosePullRequestCreationWasInterrupted(t *testing.T) {
	profile, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	contents := make(map[string]string, len(profile))
	for _, file := range profile {
		contents[file.Path] = file.Content
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/octo/vault", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"id":99,"name":"vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"object":{"sha":"base-sha"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/ref/heads/openvaultdb/onboard-conn-1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"object":{"sha":"recovery-sha"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/contents/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ref") == "base-sha" {
			writeNotFound(w)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/repos/octo/vault/contents/")
		content, ok := contents[path]
		if !ok {
			writeNotFound(w)
			return
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(content))
		_, _ = fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`, encoded)
	})
	mux.HandleFunc("/repos/octo/vault/pulls", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, `[]`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"number":8,"html_url":"https://github.test/octo/vault/pull/8"}`)
	})
	mux.HandleFunc("/repos/octo/vault/commits/recovery-sha", func(w http.ResponseWriter, _ *http.Request) {
		files := make([]map[string]string, 0, len(profile))
		for _, file := range profile {
			files = append(files, map[string]string{"filename": file.Path, "status": "added"})
		}
		response := map[string]any{"sha": "recovery-sha", "parents": []map[string]string{{"sha": "base-sha"}}, "files": files}
		_ = json.NewEncoder(w).Encode(response)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	provider, err := NewGitHubProvider(new(recordingMinter), server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	result, err := provider.OpenPullRequest(context.Background(), OpenRequest{
		ConnectionID: "conn-1", Branch: "openvaultdb/onboard-conn-1", InstallationID: 42,
		Owner: "octo", Repository: "vault", ExpectedRepositoryID: 99, ExpectedBaseHeadSHA: "base-sha",
		InGitDBCLIVersion: InGitDBCLIVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.HeadSHA != "recovery-sha" || result.PRNumber != 8 {
		t.Fatalf("unexpected recovered branch receipt: %+v", result)
	}
}

func TestGitHubProviderRefreshRecoversExactHeadPullRequest(t *testing.T) {
	profile, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	contents := make(map[string]string, len(profile))
	for _, file := range profile {
		contents[file.Path] = file.Content
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/octo/vault", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"id":99,"name":"vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"object":{"sha":"base-sha"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/pulls", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("head") != "octo:openvaultdb/onboard-conn-1" || r.URL.Query().Get("base") != "main" {
			t.Fatalf("unexpected pull-request recovery query: %s", r.URL.RawQuery)
		}
		_, _ = fmt.Fprint(w, `[{"number":7,"state":"open","html_url":"https://github.test/octo/vault/pull/7","head":{"ref":"openvaultdb/onboard-conn-1","sha":"head-sha"},"base":{"ref":"main","repo":{"id":99}}}]`)
	})
	mux.HandleFunc("/repos/octo/vault/pulls/7", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"number":7,"state":"open","html_url":"https://github.test/octo/vault/pull/7","head":{"ref":"openvaultdb/onboard-conn-1","sha":"head-sha"},"base":{"ref":"main","repo":{"id":99}}}`)
	})
	mux.HandleFunc("/repos/octo/vault/contents/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/octo/vault/contents/")
		content, ok := contents[path]
		if !ok {
			writeNotFound(w)
			return
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(content))
		_, _ = fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`, encoded)
	})
	mux.HandleFunc("/repos/octo/vault/pulls/7/files", func(w http.ResponseWriter, _ *http.Request) {
		files := make([]map[string]string, 0, len(profile))
		for _, file := range profile {
			files = append(files, map[string]string{"filename": file.Path, "status": "added"})
		}
		_ = json.NewEncoder(w).Encode(files)
	})
	mux.HandleFunc("/repos/octo/vault/commits/head-sha/check-runs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("check_name") != ValidationCheckName || r.URL.Query().Get("app_id") != "15368" {
			t.Fatalf("check query is not scoped to the reviewed job: %s", r.URL.RawQuery)
		}
		_, _ = fmt.Fprint(w, `{"total_count":1,"check_runs":[{"name":"Validate repository","head_sha":"head-sha","status":"completed","conclusion":"success"}]}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	minter := new(recordingMinter)
	provider, err := NewGitHubProvider(minter, server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	status, err := provider.RefreshOnboarding(context.Background(), StatusRequest{
		InstallationID: 42, Owner: "octo", Repository: "vault", ExpectedRepositoryID: 99,
		DefaultBranch: "main", Branch: "openvaultdb/onboard-conn-1", InGitDBCLIVersion: InGitDBCLIVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if status.State != connection4ovdb.OnboardingReadyToMerge || status.PRNumber != 7 || status.PRHeadSHA != "head-sha" || status.CheckedHeadSHA != "head-sha" {
		t.Fatalf("unexpected reconciled status: %+v", status)
	}
	if minter.permissions["checks"] != "read" || minter.permissions["pull_requests"] != "read" || minter.permissions["contents"] != "read" || minter.permissions["workflows"] != "" {
		t.Fatalf("unexpected status permissions: %v", minter.permissions)
	}
}

func TestGitHubProviderRefreshReadyOnlyAfterExactDefaultHeadCheck(t *testing.T) {
	profile, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	contents := make(map[string]string, len(profile))
	for _, file := range profile {
		contents[file.Path] = file.Content
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/octo/vault", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"id":99,"name":"vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`)
	})
	defaultHeadReads := 0
	mux.HandleFunc("/repos/octo/vault/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
		defaultHeadReads++
		_, _ = fmt.Fprint(w, `{"object":{"sha":"default-head"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/pulls/7", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"number":7,"state":"closed","merged":true,"merge_commit_sha":"merge-head","html_url":"https://github.test/octo/vault/pull/7","head":{"ref":"openvaultdb/onboard-conn-1","sha":"pr-head"},"base":{"ref":"main","repo":{"id":99}}}`)
	})
	mux.HandleFunc("/repos/octo/vault/contents/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/octo/vault/contents/")
		content, ok := contents[path]
		if !ok {
			writeNotFound(w)
			return
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(content))
		_, _ = fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`, encoded)
	})
	mux.HandleFunc("/repos/octo/vault/pulls/7/files", func(w http.ResponseWriter, _ *http.Request) {
		files := make([]map[string]string, 0, len(profile))
		for _, file := range profile {
			files = append(files, map[string]string{"filename": file.Path, "status": "added"})
		}
		_ = json.NewEncoder(w).Encode(files)
	})
	mux.HandleFunc("/repos/octo/vault/commits/default-head/check-runs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("check_name") != ValidationCheckName || r.URL.Query().Get("app_id") != "15368" {
			t.Fatalf("check query is not scoped to the reviewed job: %s", r.URL.RawQuery)
		}
		_, _ = fmt.Fprint(w, `{"total_count":1,"check_runs":[{"name":"Validate repository","head_sha":"default-head","status":"completed","conclusion":"success"}]}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	provider, err := NewGitHubProvider(new(recordingMinter), server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	status, err := provider.RefreshOnboarding(context.Background(), StatusRequest{
		InstallationID: 42, Owner: "octo", Repository: "vault", ExpectedRepositoryID: 99,
		DefaultBranch: "main", Branch: "openvaultdb/onboard-conn-1", PRNumber: 7,
		ExpectedPRHeadSHA: "pr-head", InGitDBCLIVersion: InGitDBCLIVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if status.State != connection4ovdb.OnboardingReady || status.MergeCommitSHA != "merge-head" || status.DefaultHeadSHA != "default-head" || status.CheckedHeadSHA != "default-head" {
		t.Fatalf("unexpected ready status: %+v", status)
	}
	if defaultHeadReads != 2 {
		t.Fatalf("default head reads = %d, want observation and post-check re-read", defaultHeadReads)
	}
}

func TestGitHubProviderRefreshAcceptsCheckedPreexistingProfile(t *testing.T) {
	profile, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	contents := make(map[string]string, len(profile))
	for _, file := range profile {
		contents[file.Path] = file.Content
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/octo/vault", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"id":99,"name":"vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"object":{"sha":"default-head"}}`)
	})
	mux.HandleFunc("/repos/octo/vault/pulls", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `[]`)
	})
	mux.HandleFunc("/repos/octo/vault/contents/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/octo/vault/contents/")
		content, ok := contents[path]
		if !ok {
			writeNotFound(w)
			return
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(content))
		_, _ = fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`, encoded)
	})
	mux.HandleFunc("/repos/octo/vault/commits/default-head/check-runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"total_count":1,"check_runs":[{"name":"Validate repository","head_sha":"default-head","status":"completed","conclusion":"success"}]}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	provider, err := NewGitHubProvider(new(recordingMinter), server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	status, err := provider.RefreshOnboarding(context.Background(), StatusRequest{
		InstallationID: 42, Owner: "octo", Repository: "vault", ExpectedRepositoryID: 99,
		DefaultBranch: "main", Branch: "openvaultdb/onboard-conn-1", InGitDBCLIVersion: InGitDBCLIVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if status.State != connection4ovdb.OnboardingReady || !status.ProfilePreexisting || status.PRNumber != 0 || status.CheckedHeadSHA != "default-head" {
		t.Fatalf("unexpected preexisting-profile status: %+v", status)
	}
}

func assertInstallationAuth(t *testing.T, r *http.Request) {
	t.Helper()
	if got := r.Header.Get("Authorization"); got != "Bearer installation-secret" {
		t.Fatalf("authorization = %q", got)
	}
}

func writeNotFound(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprint(w, `{"message":"Not Found"}`)
}
