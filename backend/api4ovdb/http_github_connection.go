package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
)

var (
	startGitHubConnection    = facade4ovdb.StartGitHubConnection
	completeGitHubConnection = facade4ovdb.CompleteGitHubConnection
	refreshGitHubConnection  = facade4ovdb.RefreshGitHubConnection
)

func httpPostStartGitHubConnection(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, startGitHubConnection)
}

func httpPostRefreshGitHubConnection(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, refreshGitHubConnection)
}

func httpPostCompleteGitHubConnection(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, completeGitHubConnection)
}
