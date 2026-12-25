package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
)

// facade seams for testing
var (
	setGitHubGrant    = facade4ovdb.SetGitHubGrant
	getGitHubGrant    = facade4ovdb.GetGitHubGrant
	revokeGitHubGrant = facade4ovdb.RevokeGitHubGrant
)

// httpPostSetGitHubGrant creates or updates the GitHub grant of a space.
func httpPostSetGitHubGrant(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, setGitHubGrant)
}

// httpGetGitHubGrant returns the GitHub grant of a space (grant=null if none).
// Expects a `spaceID` query string parameter.
func httpGetGitHubGrant(w http.ResponseWriter, r *http.Request) {
	serveSpaceGet(w, r, getGitHubGrant)
}

// httpPostRevokeGitHubGrant marks the GitHub grant of a space as revoked.
func httpPostRevokeGitHubGrant(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, revokeGitHubGrant)
}
