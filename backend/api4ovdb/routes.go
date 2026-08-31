package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/sneat-go-core/extension"
)

// RegisterHttpRoutes registers OVDB routes.
func RegisterHttpRoutes(handle extension.HTTPHandleFunc) {
	// OpenVaultDB selected-repository connection and data-free onboarding.
	handle(http.MethodPost, "/v0/ovdb/github_connection/start", httpPostStartGitHubConnection)
	handle(http.MethodPost, "/v0/ovdb/github_connection/restart", httpPostStartGitHubConnection)
	handle(http.MethodPost, "/v0/ovdb/github_connection/complete", httpPostCompleteGitHubConnection)
	handle(http.MethodPost, "/v0/ovdb/github_connection/status", httpPostRefreshGitHubConnection)
	handle(http.MethodPost, "/v0/ovdb/github_export/start", httpPostStartGitHubExport)
	handle(http.MethodPost, "/v0/ovdb/github_export/status", httpPostRefreshGitHubExport)

	// Endpoints for managing the GitHub access grant of a space (space admins only)
	handle(http.MethodPost, "/v0/ovdb/set_github_grant", httpPostSetGitHubGrant)
	handle(http.MethodGet, "/v0/ovdb/github_grant", httpGetGitHubGrant)
	handle(http.MethodPost, "/v0/ovdb/revoke_github_grant", httpPostRevokeGitHubGrant)

	// Storage mode 3 (space-storage-strategy.md): migrate a space's Firestore
	// data into its granted GitHub repo, and verify the two are in sync.
	handle(http.MethodPost, "/v0/ovdb/migrate_to_github", httpPostMigrateToGitHub)
	handle(http.MethodPost, "/v0/ovdb/verify_github", httpPostVerifyGitHub)

	// Endpoints for managing the OpenVaultDB-server grant of a space (space admins only)
	handle(http.MethodGet, "/v0/ovdb/server_grant", httpGetServerGrant)
	handle(http.MethodPost, "/v0/ovdb/set_server_grant", httpPostSetServerGrant)
	handle(http.MethodPost, "/v0/ovdb/revoke_server_grant", httpPostRevokeServerGrant)

	// Endpoints for managing per-user private OVDB credentials (authenticated user, own doc)
	handle(http.MethodPost, "/v0/ovdb/set_user_credentials", httpPostSetUserCredentials)
	handle(http.MethodPost, "/v0/ovdb/delete_user_credentials", httpPostDeleteUserCredentials)
}
