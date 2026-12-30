package api4ovdb

import (
	"net/http"
	"testing"
)

func TestRegisterHttpRoutes(t *testing.T) {
	type routeKey struct{ method, path string }
	registered := make(map[routeKey]bool)
	RegisterHttpRoutes(func(method, path string, handler http.HandlerFunc) {
		registered[routeKey{method, path}] = true
	})

	expected := []routeKey{
		{http.MethodPost, "/v0/ovdb/device_auth/code"},
		{http.MethodPost, "/v0/ovdb/device_auth/token"},
		{http.MethodGet, "/v0/ovdb/device_auth/userinfo"},
		{http.MethodPost, "/v0/ovdb/device_auth/revoke"},
		{http.MethodGet, "/v0/ovdb/device_auth/preview"},
		{http.MethodPost, "/v0/ovdb/device_auth/decision"},
		{http.MethodGet, "/v0/ovdb/device_auth/devices"},
		{http.MethodPost, "/v0/ovdb/device_auth/devices/revoke"},
		{http.MethodGet, "/v0/ovdb/cloud/databases"},
		{http.MethodGet, "/v0/ovdb/cloud/database"},
		{http.MethodPost, "/v0/ovdb/demo/sessions"},
		{http.MethodGet, "/v0/ovdb/demo/session"},
		{http.MethodGet, "/v0/ovdb/demo/session/browser"},
		{http.MethodPost, "/v0/ovdb/demo/session/end"},
		{http.MethodPost, "/v0/ovdb/github_connection/start"},
		{http.MethodPost, "/v0/ovdb/github_connection/restart"},
		{http.MethodPost, "/v0/ovdb/github_connection/complete"},
		{http.MethodPost, "/v0/ovdb/github_connection/status"},
		{http.MethodPost, "/v0/ovdb/github_export/start"},
		{http.MethodPost, "/v0/ovdb/github_export/status"},
		{http.MethodGet, "/v0/ovdb/repo_saving"},
		{http.MethodPost, "/v0/ovdb/start_repo_saving"},
		{http.MethodPost, "/v0/ovdb/complete_repo_sign_in"},
		{http.MethodGet, "/v0/ovdb/repo_choices"},
		{http.MethodPost, "/v0/ovdb/choose_repo"},
		{http.MethodPost, "/v0/ovdb/stop_repo_saving"},
		{http.MethodGet, "/v0/ovdb/github_grant"},
		{http.MethodPost, "/v0/ovdb/revoke_github_grant"},
		{http.MethodPost, "/v0/ovdb/migrate_to_github"},
		{http.MethodPost, "/v0/ovdb/verify_github"},
		// OVDB-server grant routes
		{http.MethodGet, "/v0/ovdb/server_grant"},
		{http.MethodPost, "/v0/ovdb/set_server_grant"},
		{http.MethodPost, "/v0/ovdb/revoke_server_grant"},
		// per-user credential routes
		{http.MethodPost, "/v0/ovdb/set_user_credentials"},
		{http.MethodPost, "/v0/ovdb/delete_user_credentials"},
		{http.MethodPost, "/v0/ovdb/sandbox"},
		{http.MethodGet, "/v0/ovdb/sandbox"},
		{http.MethodDelete, "/v0/ovdb/sandbox"},
		{http.MethodPost, "/v0/ovdb/sandbox/query"},
	}
	for _, e := range expected {
		if !registered[e] {
			t.Errorf("expected route %s %s to be registered", e.method, e.path)
		}
	}
	if len(registered) != len(expected) {
		t.Errorf("expected %d routes, got %d", len(expected), len(registered))
	}
}
