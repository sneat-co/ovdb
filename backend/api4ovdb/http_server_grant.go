package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/apicore"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

// facade seams for testing
var (
	setServerGrant    = facade4ovdb.SetServerGrant
	getServerGrant    = facade4ovdb.GetServerGrant
	revokeServerGrant = facade4ovdb.RevokeServerGrant
)

// httpPostSetServerGrant creates or updates the OVDB-server grant of a space.
func httpPostSetServerGrant(w http.ResponseWriter, r *http.Request) {
	var request facade4ovdb.SetServerGrantRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	response, err := setServerGrant(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}

// httpGetServerGrant returns the OVDB-server grant of a space (grant=null if none).
// Expects a `spaceID` query string parameter.
func httpGetServerGrant(w http.ResponseWriter, r *http.Request) {
	ctx, err := verifyRequestAndCreateUserContext(w, r, verify.NoContentAuthRequired)
	if err != nil {
		return
	}
	request := dto4spaceus.SpaceRequest{SpaceID: coretypes.SpaceID(r.URL.Query().Get("spaceID"))}
	response, err := getServerGrant(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}

// httpPostRevokeServerGrant marks the OVDB-server grant of a space as revoked.
func httpPostRevokeServerGrant(w http.ResponseWriter, r *http.Request) {
	var request dto4spaceus.SpaceRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	response, err := revokeServerGrant(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}
