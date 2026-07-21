package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
)

// facade seams for testing
var (
	setUserOvdbCredentials    = facade4ovdb.SetUserOvdbCredentials
	deleteUserOvdbCredentials = facade4ovdb.DeleteUserOvdbCredentials
)

// httpPostSetUserCredentials stores per-space OVDB credentials in the user's private doc.
// The token is accepted but NEVER echoed back in the response.
func httpPostSetUserCredentials(w http.ResponseWriter, r *http.Request) {
	var request facade4ovdb.SetUserOvdbCredentialsRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	if err = setUserOvdbCredentials(ctx, request); err != nil {
		apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, nil)
		return
	}
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, nil, &struct{}{})
}

// httpPostDeleteUserCredentials removes per-space OVDB credentials from the user's private doc.
func httpPostDeleteUserCredentials(w http.ResponseWriter, r *http.Request) {
	var request facade4ovdb.DeleteUserOvdbCredentialsRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	if err = deleteUserOvdbCredentials(ctx, request); err != nil {
		apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, nil)
		return
	}
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, nil, &struct{}{})
}
