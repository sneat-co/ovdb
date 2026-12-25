package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
)

// facade seams for testing
var (
	setServerGrant    = facade4ovdb.SetServerGrant
	getServerGrant    = facade4ovdb.GetServerGrant
	revokeServerGrant = facade4ovdb.RevokeServerGrant
)

// httpPostSetServerGrant creates or updates the OVDB-server grant of a space.
func httpPostSetServerGrant(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, setServerGrant)
}

// httpGetServerGrant returns the OVDB-server grant of a space (grant=null if none).
// Expects a `spaceID` query string parameter.
func httpGetServerGrant(w http.ResponseWriter, r *http.Request) {
	serveSpaceGet(w, r, getServerGrant)
}

// httpPostRevokeServerGrant marks the OVDB-server grant of a space as revoked.
func httpPostRevokeServerGrant(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, revokeServerGrant)
}
