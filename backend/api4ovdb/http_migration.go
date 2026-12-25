package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
)

// facade seams for testing
var (
	migrateToGitHub = facade4ovdb.MigrateToGitHub
	verifyGitHub    = facade4ovdb.VerifyGitHub
)

// httpPostMigrateToGitHub migrates a space's Firestore data into its granted
// GitHub repo. Space admins only (enforced in the facade).
func httpPostMigrateToGitHub(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, migrateToGitHub)
}

// httpPostVerifyGitHub compares a space's Firestore data against its granted
// GitHub repo and reports divergences. Space admins only (enforced in the facade).
func httpPostVerifyGitHub(w http.ResponseWriter, r *http.Request) {
	servePost(w, r, verifyGitHub)
}
