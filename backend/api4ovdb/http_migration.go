package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/apicore"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
)

// facade seams for testing
var (
	migrateToGitHub = facade4ovdb.MigrateToGitHub
	verifyGitHub    = facade4ovdb.VerifyGitHub
)

// httpPostMigrateToGitHub migrates a space's Firestore data into its granted
// GitHub repo. Space admins only (enforced in the facade).
func httpPostMigrateToGitHub(w http.ResponseWriter, r *http.Request) {
	var request facade4ovdb.MigrateToGitHubRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	response, err := migrateToGitHub(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}

// httpPostVerifyGitHub compares a space's Firestore data against its granted
// GitHub repo and reports divergences. Space admins only (enforced in the facade).
func httpPostVerifyGitHub(w http.ResponseWriter, r *http.Request) {
	var request dto4spaceus.SpaceRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	response, err := verifyGitHub(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}
