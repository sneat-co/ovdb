package api4ovdb

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
)

func TestHttpPostStartGitHubConnection(t *testing.T) {
	mockVerify(t)
	original := startGitHubConnection
	t.Cleanup(func() { startGitHubConnection = original })
	var got dto4spaceus.SpaceRequest
	startGitHubConnection = func(_ facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.StartGitHubConnectionResponse, error) {
		got = request
		return facade4ovdb.StartGitHubConnectionResponse{
			AuthorizationURL: "https://github.test/apps/openvaultdb/installations/new?state=opaque",
			State:            "opaque", ExpiresAt: time.Date(2026, 8, 31, 12, 10, 0, 0, time.UTC),
		}, nil
	}
	body, _ := json.Marshal(dto4spaceus.SpaceRequest{SpaceID: "space-1"})
	w := httptest.NewRecorder()
	httpPostStartGitHubConnection(w, httptest.NewRequest(http.MethodPost, "/v0/ovdb/github_connection/start", bytes.NewReader(body)))
	if w.Code != http.StatusOK || got.SpaceID != "space-1" {
		t.Fatalf("status=%d request=%+v body=%s", w.Code, got, w.Body.String())
	}
}

func TestHttpPostCompleteGitHubConnection(t *testing.T) {
	mockVerify(t)
	original := completeGitHubConnection
	t.Cleanup(func() { completeGitHubConnection = original })
	var got facade4ovdb.CompleteGitHubConnectionRequest
	completeGitHubConnection = func(_ facade.ContextWithUser, request facade4ovdb.CompleteGitHubConnectionRequest) (facade4ovdb.GitHubConnectionResponse, error) {
		got = request
		return facade4ovdb.GitHubConnectionResponse{Connection: &connection4ovdb.Connection{ID: "connection-1"}}, nil
	}
	request := facade4ovdb.CompleteGitHubConnectionRequest{
		State: "opaque", Code: "code", InstallationID: 42, Owner: "octo", Repository: "vault",
	}
	body, _ := json.Marshal(request)
	w := httptest.NewRecorder()
	httpPostCompleteGitHubConnection(w, httptest.NewRequest(http.MethodPost, "/v0/ovdb/github_connection/complete", bytes.NewReader(body)))
	if w.Code != http.StatusOK || got.InstallationID != 42 || got.Owner != "octo" || got.Repository != "vault" {
		t.Fatalf("status=%d request=%+v body=%s", w.Code, got, w.Body.String())
	}
}

func TestHttpPostRefreshGitHubConnection(t *testing.T) {
	mockVerify(t)
	original := refreshGitHubConnection
	t.Cleanup(func() { refreshGitHubConnection = original })
	var got facade4ovdb.RefreshGitHubConnectionRequest
	refreshGitHubConnection = func(_ facade.ContextWithUser, request facade4ovdb.RefreshGitHubConnectionRequest) (facade4ovdb.GitHubConnectionResponse, error) {
		got = request
		return facade4ovdb.GitHubConnectionResponse{Connection: &connection4ovdb.Connection{ID: "recovered-connection"}}, nil
	}
	request := facade4ovdb.RefreshGitHubConnectionRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: "space-1"},
	}
	body, _ := json.Marshal(request)
	w := httptest.NewRecorder()
	httpPostRefreshGitHubConnection(w, httptest.NewRequest(http.MethodPost, "/v0/ovdb/github_connection/status", bytes.NewReader(body)))
	if w.Code != http.StatusOK || got.SpaceID != "space-1" || got.ConnectionID != "" {
		t.Fatalf("status=%d request=%+v body=%s", w.Code, got, w.Body.String())
	}
}
