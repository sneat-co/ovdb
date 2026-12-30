package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/sneat-go-core/extension"
)

// RegisterHttpRoutes registers OVDB routes.
func RegisterHttpRoutes(handle extension.HTTPHandleFunc) {
	// OAuth 2.0 device authorization endpoints. cloud.openvaultdb.com exposes
	// the stable public paths and proxies these backend-owned handlers.
	handle(http.MethodPost, "/v0/ovdb/device_auth/code", httpPostDeviceAuthorizationCode)
	handle(http.MethodPost, "/v0/ovdb/device_auth/token", httpPostDeviceAuthorizationToken)
	handle(http.MethodGet, "/v0/ovdb/device_auth/userinfo", httpGetDeviceAuthorizationUserInfo)
	handle(http.MethodPost, "/v0/ovdb/device_auth/revoke", httpPostDeviceAuthorizationRevoke)
	handle(http.MethodGet, "/v0/ovdb/device_auth/preview", httpGetDeviceAuthorizationPreview)
	handle(http.MethodPost, "/v0/ovdb/device_auth/decision", httpPostDeviceAuthorizationDecision)
	handle(http.MethodGet, "/v0/ovdb/device_auth/devices", httpGetAuthorizedDevices)
	handle(http.MethodPost, "/v0/ovdb/device_auth/devices/revoke", httpPostRevokeAuthorizedDevice)

	// Read-only, device-token authenticated catalogue of existing Space
	// registrations. The public Cloudflare façade owns the /api paths.
	handle(http.MethodGet, "/v0/ovdb/cloud/databases", httpGetCloudDatabases)
	handle(http.MethodGet, "/v0/ovdb/cloud/database", httpGetCloudDatabase)
	handle(http.MethodPost, "/v0/ovdb/demo/sessions", httpPostDemoSession)
	// SDK/device-token metadata path. The Cloudflare public route is
	// GET /api/demo/session and preserves this device-auth boundary.
	handle(http.MethodGet, "/v0/ovdb/demo/session", httpGetDemoSession)
	// Firebase browser identity has a separate relay coordinate and must not
	// replace the SDK endpoint's device-token authentication.
	handle(http.MethodGet, "/v0/ovdb/demo/session/browser", httpGetDemoSessionBrowser)
	handle(http.MethodPost, "/v0/ovdb/demo/session/end", httpPostEndDemoSession)

	// Registered-user writable copy-on-write branches of the six public demo
	// PostgreSQL databases. All SQL stays behind the verified backend identity.
	handle(http.MethodPost, "/v0/ovdb/sandbox", httpPostWritableSandbox)
	handle(http.MethodGet, "/v0/ovdb/sandbox", httpGetWritableSandbox)
	handle(http.MethodDelete, "/v0/ovdb/sandbox", httpDeleteWritableSandbox)
	handle(http.MethodPost, "/v0/ovdb/sandbox/query", httpPostWritableSandboxQuery)

	// OpenVaultDB Cloud selected-repository connection and data-free onboarding.
	handle(http.MethodPost, "/v0/ovdb/github_connection/start", httpPostStartGitHubConnection)
	handle(http.MethodPost, "/v0/ovdb/github_connection/restart", httpPostStartGitHubConnection)
	handle(http.MethodPost, "/v0/ovdb/github_connection/complete", httpPostCompleteGitHubConnection)
	handle(http.MethodPost, "/v0/ovdb/github_connection/status", httpPostRefreshGitHubConnection)
	handle(http.MethodPost, "/v0/ovdb/github_export/start", httpPostStartGitHubExport)
	handle(http.MethodPost, "/v0/ovdb/github_export/status", httpPostRefreshGitHubExport)

	// Automatic saving of a Space to a private GitHub repository.
	handle(http.MethodGet, "/v0/ovdb/repo_saving", httpGetRepoSaving)
	handle(http.MethodPost, "/v0/ovdb/start_repo_saving", httpPostStartRepoSaving)
	handle(http.MethodPost, "/v0/ovdb/complete_repo_sign_in", httpPostCompleteRepoSignIn)
	handle(http.MethodGet, "/v0/ovdb/repo_choices", httpGetRepoChoices)
	handle(http.MethodPost, "/v0/ovdb/choose_repo", httpPostChooseRepo)
	handle(http.MethodPost, "/v0/ovdb/stop_repo_saving", httpPostStopRepoSaving)

	// Endpoints for managing the GitHub access grant of a space (space admins only)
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
