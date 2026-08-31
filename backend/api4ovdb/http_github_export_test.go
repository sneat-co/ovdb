package api4ovdb

import (
	"bytes"
	"encoding/json"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHttpPostGitHubExportStart(t *testing.T) {
	mockVerify(t)
	old := startGitHubExport
	t.Cleanup(func() { startGitHubExport = old })
	var got facade4ovdb.StartGitHubExportRequest
	startGitHubExport = func(_ facade.ContextWithUser, r facade4ovdb.StartGitHubExportRequest) (facade4ovdb.GitHubExportResponse, error) {
		got = r
		return facade4ovdb.GitHubExportResponse{Export: &export4ovdb.Receipt{ID: "e"}}, nil
	}
	body, _ := json.Marshal(facade4ovdb.StartGitHubExportRequest{SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: "s"}, IdempotencyKey: "k"})
	w := httptest.NewRecorder()
	httpPostStartGitHubExport(w, httptest.NewRequest(http.MethodPost, "/v0/ovdb/github_export/start", bytes.NewReader(body)))
	if w.Code != http.StatusOK || got.SpaceID != "s" || got.IdempotencyKey != "k" {
		t.Fatalf("status=%d request=%+v", w.Code, got)
	}
}
func TestHttpPostGitHubExportStatus(t *testing.T) {
	mockVerify(t)
	old := refreshGitHubExport
	t.Cleanup(func() { refreshGitHubExport = old })
	var got facade4ovdb.StatusGitHubExportRequest
	refreshGitHubExport = func(_ facade.ContextWithUser, r facade4ovdb.StatusGitHubExportRequest) (facade4ovdb.GitHubExportResponse, error) {
		got = r
		return facade4ovdb.GitHubExportResponse{Export: &export4ovdb.Receipt{ID: "e"}}, nil
	}
	body, _ := json.Marshal(facade4ovdb.StatusGitHubExportRequest{SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: "s"}, ExportID: "e"})
	w := httptest.NewRecorder()
	httpPostRefreshGitHubExport(w, httptest.NewRequest(http.MethodPost, "/v0/ovdb/github_export/status", bytes.NewReader(body)))
	if w.Code != http.StatusOK || got.SpaceID != "s" || got.ExportID != "e" {
		t.Fatalf("status=%d request=%+v", w.Code, got)
	}
}
