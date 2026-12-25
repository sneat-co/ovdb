package api4ovdb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sneat-co/ovdb/backend/const4ovdb"
)

// The real facade behind the endpoint: the client gets the reason, not only a
// status. No database is configured, so a write attempt would fail differently.
func TestHttpPostSetGitHubGrant_saysWhyControlCannotBeChecked(t *testing.T) {
	mockVerify(t)
	t.Setenv(const4ovdb.EnvGitHubOAuthClientID, "")
	t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, "")
	req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/set_github_grant",
		strings.NewReader(`{"spaceID":"space1","installationID":42,"repo":"owner/repo"}`))
	w := httptest.NewRecorder()

	httpPostSetGitHubGrant(w, req)

	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusInternalServerError ||
		!strings.Contains(body.Error.Message, const4ovdb.EnvGitHubOAuthClientID) ||
		!strings.Contains(body.Error.Message, "trying again will not help") {
		t.Fatalf("status %d, message %q", w.Code, body.Error.Message)
	}
}
