package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/apicore"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
)

var (
	startGitHubConnection    = facade4ovdb.StartGitHubConnection
	completeGitHubConnection = facade4ovdb.CompleteGitHubConnection
	refreshGitHubConnection  = facade4ovdb.RefreshGitHubConnection
)

func httpPostStartGitHubConnection(w http.ResponseWriter, r *http.Request) {
	var request dto4spaceus.SpaceRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	response, err := startGitHubConnection(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}

func httpPostRefreshGitHubConnection(w http.ResponseWriter, r *http.Request) {
	var request facade4ovdb.RefreshGitHubConnectionRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	response, err := refreshGitHubConnection(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}

func httpPostCompleteGitHubConnection(w http.ResponseWriter, r *http.Request) {
	var request facade4ovdb.CompleteGitHubConnectionRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	response, err := completeGitHubConnection(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}
