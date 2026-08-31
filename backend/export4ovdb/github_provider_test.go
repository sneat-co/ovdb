package export4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitHubProviderRefreshMatrix(t *testing.T) {
	tests := []struct {
		name                                                       string
		prHead, defaultHead, state, conclusion, runStatus, compare string
		merged                                                     bool
		status                                                     int
		want                                                       State
		wantErr                                                    bool
	}{
		{"exact success", "export-head", "base", "open", "success", "completed", "", false, 200, StateReadyToMerge, false},
		{"pending", "export-head", "base", "open", "", "queued", "", false, 200, StateCreating, false},
		{"unavailable", "export-head", "base", "open", "", "", "", false, 500, StateCreating, true},
		{"cancelled", "export-head", "base", "open", "cancelled", "completed", "", false, 200, StateChecksFailed, false},
		{"timed out", "export-head", "base", "open", "timed_out", "completed", "", false, 200, StateChecksFailed, false},
		{"closed unmerged", "export-head", "base", "closed", "", "", "", false, 200, StateClosedUnmerged, false},
		{"merged ancestry", "export-head", "current", "closed", "", "", "behind", true, 200, StateMerged, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/repos/owner/repo") {
					_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "private": true, "name": "repo", "owner": map[string]string{"login": "owner"}})
					return
				}
				if strings.HasSuffix(r.URL.Path, "/pulls/7") {
					if tc.status != 200 {
						w.WriteHeader(tc.status)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"number": 7, "state": tc.state, "merged": tc.merged, "merge_commit_sha": "merge-sha", "head": map[string]string{"sha": tc.prHead}})
					return
				}
				if strings.Contains(r.URL.Path, "/git/ref/heads/main") {
					_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": tc.defaultHead}})
					return
				}
				if strings.Contains(r.URL.Path, "/compare/") {
					_ = json.NewEncoder(w).Encode(map[string]any{"status": tc.compare})
					return
				}
				if strings.HasSuffix(r.URL.Path, "/check-runs") {
					if tc.status != 200 {
						w.WriteHeader(tc.status)
						return
					}
					runs := []any{}
					if tc.runStatus != "" {
						runs = []any{map[string]string{"head_sha": "export-head", "status": tc.runStatus, "conclusion": tc.conclusion}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "check_runs": runs})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()
			p, _ := NewGitHubProvider(func(context.Context, int64, string, map[string]string) (string, error) { return "token", nil }, srv.Client(), srv.URL)
			r := &Receipt{InstallationID: 1, Owner: "owner", Repository: "repo", Branch: "main", PRNumber: 7, ExportHeadSHA: "export-head", BaseHeadSHA: "base", State: StateCreating}
			got, err := p.RefreshExport(context.Background(), r)
			if tc.wantErr {
				if err == nil || !errors.Is(err, ErrExportConflict) && tc.name != "unavailable" {
					t.Fatalf("expected error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.State != tc.want {
				t.Fatalf("state=%s want %s", got.State, tc.want)
			}
		})
	}
}

func TestGitHubProviderRefreshRejectsStaleHeads(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/repos/o/r") {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "private": true, "name": "r", "owner": map[string]string{"login": "o"}})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/pulls/7") {
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "open", "head": map[string]string{"sha": "new-head"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "base"}})
	}))
	defer srv.Close()
	p, _ := NewGitHubProvider(func(context.Context, int64, string, map[string]string) (string, error) { return "token", nil }, srv.Client(), srv.URL)
	r := &Receipt{InstallationID: 1, Owner: "o", Repository: "r", Branch: "main", PRNumber: 7, ExportHeadSHA: "old-head"}
	if _, err := p.RefreshExport(context.Background(), r); !errors.Is(err, ErrExportConflict) {
		t.Fatalf("expected stale conflict, got %v", err)
	}
}

func TestGitHubProviderValidationAndTokenFailures(t *testing.T) {
	if _, err := NewGitHubProvider(nil, nil, ""); err == nil {
		t.Fatal("expected missing token source error")
	}
	p, err := NewGitHubProvider(func(context.Context, int64, string, map[string]string) (string, error) {
		return "", errors.New("mint failed")
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.CreateExport(context.Background(), nil, Snapshot{}, ""); err == nil {
		t.Fatal("expected connection validation")
	}
	if _, err = p.RefreshExport(context.Background(), nil); !errors.Is(err, ErrExportNotFound) {
		t.Fatalf("nil receipt: %v", err)
	}
	if _, err = p.RefreshExport(context.Background(), &Receipt{InstallationID: 1, Owner: "o", Repository: "r"}); err == nil {
		t.Fatal("expected receipt identity validation")
	}
	c := &connection4ovdb.Connection{InstallationID: 1, Owner: "o", Name: "r", Branch: "main"}
	if _, err = p.CreateExport(context.Background(), c, Snapshot{SpaceID: "s", SchemaIdentity: SneatAppSpaceExportProfile}, "k"); err == nil {
		t.Fatal("expected token failure")
	}
}
func TestGitHubProviderRefreshRejectsVisibilityDrift(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/repos/o/r") {
			_, _ = w.Write([]byte(`{"id":2,"private":false}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	p, _ := NewGitHubProvider(func(context.Context, int64, string, map[string]string) (string, error) { return "token", nil }, srv.Client(), srv.URL)
	_, err := p.RefreshExport(context.Background(), &Receipt{InstallationID: 1, RepositoryID: 2, Owner: "o", Repository: "r", Branch: "main", PRNumber: 1, ExportHeadSHA: "h"})
	if !errors.Is(err, ErrExportDisconnected) {
		t.Fatalf("expected visibility drift, got %v", err)
	}
}

func TestGitHubProviderCreateExportUsesOneCommitAndPreservesBase(t *testing.T) {
	var commits, refs int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/repos/owner/repo"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "private": true, "name": "repo", "owner": map[string]string{"login": "owner"}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/git/ref/heads/main"):
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "base"}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/git/commits/base"):
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": "base", "tree": map[string]string{"sha": "tree"}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/git/trees/tree"):
			_ = json.NewEncoder(w).Encode(map[string]any{"tree": []any{map[string]string{"path": "README.md", "type": "blob"}}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/trees"):
			_ = json.NewEncoder(w).Encode(map[string]string{"sha": "new-tree"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/commits"):
			commits++
			_ = json.NewEncoder(w).Encode(map[string]string{"sha": "export-head"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/refs"):
			refs++
			_ = json.NewEncoder(w).Encode(map[string]any{"ref": "refs/heads/branch"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 7, "html_url": "https://github.test/pr/7"})
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "check_runs": []any{map[string]string{"name": "Validate repository", "head_sha": "export-head", "status": "completed", "conclusion": "success"}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	p, _ := NewGitHubProvider(func(context.Context, int64, string, map[string]string) (string, error) { return "token", nil }, srv.Client(), srv.URL)
	c := &connection4ovdb.Connection{InstallationID: 1, RepositoryID: 2, Owner: "owner", Name: "repo", Branch: "main"}
	s := Snapshot{SpaceID: "space-a", SchemaIdentity: SneatAppSpaceExportProfile, Files: []File{{Path: "sneat/spaces/space-a/a.yaml", Content: []byte("a: b")}}}
	r, err := p.CreateExport(context.Background(), c, s, "key")
	if err != nil {
		t.Fatal(err)
	}
	if r.State != StateReadyToMerge || commits != 1 || refs != 1 {
		t.Fatalf("receipt=%+v commits=%d refs=%d", r, commits, refs)
	}
}

/*
func TestGitHubProviderCreateExportRejectsPublicRepositoryAndExistingSpace(t *testing.T) {
	for _, existing := range []bool{false,true} { t.Run(fmt.Sprintf("existing=%t",existing),func(t *testing.T){
		srv:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){w.Header().Set("Content-Type","application/json");if strings.HasSuffix(r.URL.Path,"/git/ref/heads/main"){_ = json.NewEncoder(w).Encode(map[string]any{"object":map[string]string{"sha":"base"}});return};if strings.HasSuffix(r.URL.Path,"/git/commits/base"){_ = json.NewEncoder(w).Encode(map[string]any{"tree":map[string]string{"sha":"tree"}});return};if strings.HasSuffix(r.URL.Path,"/git/trees/tree"){path:="README";if existing{path="sneat/spaces/space-a/old"};_ = json.NewEncoder(w).Encode(map[string]any{"tree":[]any{map[string]string{"path":path,"type":"blob"}}});return};w.WriteHeader(http.StatusNotFound)}));defer srv.Close();p,_:=NewGitHubProvider(func(context.Context,int64,string,map[string]string)(string,error){return "token",nil},srv.Client(),srv.URL);c:=&connection4ovdb.Connection{InstallationID:1,RepositoryID:2,Owner:"owner",Name:"repo",Branch:"main"};_,err:=p.CreateExport(context.Background(),c,Snapshot{SpaceID:"space-a",SchemaIdentity:SneatAppSpaceExportProfile,Files:[]File{{Path:"sneat/spaces/space-a/a"}}},"key");if existing&&!errors.Is(err,ErrExportConflict){t.Fatalf("expected conflict, got %v",err)}
	})}
}
*/
