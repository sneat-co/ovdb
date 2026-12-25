package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
)

var startGitHubExport = facade4ovdb.StartGitHubExport
var refreshGitHubExport = facade4ovdb.RefreshGitHubExport

func httpPostStartGitHubExport(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, startGitHubExport)
}

func httpPostRefreshGitHubExport(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, refreshGitHubExport)
}
