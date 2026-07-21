package migrate2ovdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	dalgo2ghingitdb "github.com/ingitdb/dalgo2ingitdb4github"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
)

// staticTokenProvider is a test token provider (mimics token4ovdb's provider
// shape without minting anything).
type staticTokenProvider string

func (p staticTokenProvider) Token(context.Context) (string, error) { return string(p), nil }

// TestNewRepoAccessFromGrant_ParsesRepo checks owner/repo/branch wiring.
func TestNewRepoAccessFromGrant_ParsesRepo(t *testing.T) {
	grant := &dbo4ovdb.GitHubGrantDbo{Repo: "octo/data", Branch: "trunk", InstallationID: 7, Status: dbo4ovdb.GitHubGrantStatusActive}
	access, err := NewRepoAccessFromGrant(grant, staticTokenProvider("t"))
	if err != nil {
		t.Fatalf("NewRepoAccessFromGrant: %v", err)
	}
	if access.Owner != "octo" || access.Repo != "data" || access.Branch != "trunk" {
		t.Errorf("unexpected access: %+v", access)
	}
}

// TestMigrate_RealAdapterWiring drives a migration through the real
// dalgo2ingitdb4github TreeWriter against an httptest GitHub server, proving the
// token provider is consulted on every request and the commit flow completes.
func TestMigrate_RealAdapterWiring(t *testing.T) {
	var authedRequests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("request %s %s missing/wrong token: %q", r.Method, r.URL.Path, got)
		} else {
			atomic.AddInt32(&authedRequests, 1)
		}
		path := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(path, "/git/ref/heads/"):
			// go-github GetRef uses the singular "/git/ref/" path.
			_, _ = w.Write([]byte(`{"ref":"refs/heads/main","object":{"sha":"headcommit","type":"commit"}}`))
		case r.Method == http.MethodGet && strings.Contains(path, "/git/commits/"):
			_, _ = w.Write([]byte(`{"sha":"headcommit","tree":{"sha":"basetree"}}`))
		case r.Method == http.MethodPost && strings.Contains(path, "/git/trees"):
			_, _ = w.Write([]byte(`{"sha":"newtree"}`))
		case r.Method == http.MethodPost && strings.Contains(path, "/git/commits"):
			_, _ = w.Write([]byte(`{"sha":"newcommit"}`))
		case r.Method == http.MethodPatch && strings.Contains(path, "/git/refs/heads/"):
			_, _ = w.Write([]byte(`{"ref":"refs/heads/main","object":{"sha":"newcommit"}}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	cfg := dalgo2ghingitdb.Config{
		Owner:         "octo",
		Repo:          "data",
		Ref:           "main",
		APIBaseURL:    server.URL,
		HTTPClient:    server.Client(),
		TokenProvider: staticTokenProvider("test-token"),
	}
	writer, err := dalgo2ghingitdb.NewTreeWriter(cfg)
	if err != nil {
		t.Fatalf("NewTreeWriter: %v", err)
	}
	reader, err := dalgo2ghingitdb.NewGitHubFileReader(cfg)
	if err != nil {
		t.Fatalf("NewGitHubFileReader: %v", err)
	}
	access := &RepoAccess{Writer: writer, Reader: reader, Owner: "octo", Repo: "data", Branch: "main"}

	reader2 := fakeSpaceReader{records: sampleRecords()}
	result, err := Migrate(context.Background(), "space1", reader2, access, MigrateOptions{})
	if err != nil {
		t.Fatalf("Migrate through real adapter: %v", err)
	}
	if result.CommitSHA != "newcommit" {
		t.Errorf("expected commit sha 'newcommit', got %q", result.CommitSHA)
	}
	if atomic.LoadInt32(&authedRequests) == 0 {
		t.Error("expected the token provider to authorize GitHub requests")
	}
}
