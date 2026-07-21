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
	setGitHubGrant    = facade4ovdb.SetGitHubGrant
	getGitHubGrant    = facade4ovdb.GetGitHubGrant
	revokeGitHubGrant = facade4ovdb.RevokeGitHubGrant
)

// httpPostSetGitHubGrant creates or updates the GitHub grant of a space.
func httpPostSetGitHubGrant(w http.ResponseWriter, r *http.Request) {
	var request facade4ovdb.SetGitHubGrantRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	response, err := setGitHubGrant(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}

// httpGetGitHubGrant returns the GitHub grant of a space (grant=null if none).
// Expects a `spaceID` query string parameter.
func httpGetGitHubGrant(w http.ResponseWriter, r *http.Request) {
	ctx, err := verifyRequestAndCreateUserContext(w, r, verify.NoContentAuthRequired)
	if err != nil {
		return
	}
	request := dto4spaceus.SpaceRequest{SpaceID: coretypes.SpaceID(r.URL.Query().Get("spaceID"))}
	response, err := getGitHubGrant(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}

// httpPostRevokeGitHubGrant marks the GitHub grant of a space as revoked.
func httpPostRevokeGitHubGrant(w http.ResponseWriter, r *http.Request) {
	var request dto4spaceus.SpaceRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	response, err := revokeGitHubGrant(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}
