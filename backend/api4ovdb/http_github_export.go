package api4ovdb

import (
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"net/http"
)

var startGitHubExport = facade4ovdb.StartGitHubExport
var refreshGitHubExport = facade4ovdb.RefreshGitHubExport

func httpPostStartGitHubExport(w http.ResponseWriter, r *http.Request) {
	var q facade4ovdb.StartGitHubExportRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &q)
	if err != nil {
		return
	}
	v, err := startGitHubExport(ctx, q)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &v)
}
func httpPostRefreshGitHubExport(w http.ResponseWriter, r *http.Request) {
	var q facade4ovdb.StatusGitHubExportRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &q)
	if err != nil {
		return
	}
	v, err := refreshGitHubExport(ctx, q)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &v)
}
