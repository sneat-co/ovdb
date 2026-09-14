// Package const4ovdb defines constants for the OVDB (OpenVaultDB) extension.
//
// OVDB lets a space store its data in the user's own GitHub repository via
// inGitDB. This extension holds the control-plane metadata (access grants)
// and the GitHub App token minting used by the backend write path.
// Design: backstage/docs/roadmaps/ovdb-access-tokens-grants.md
package const4ovdb

import "github.com/sneat-co/sneat-go-core/coretypes"

// ExtensionID is the OVDB extension ID: grant docs live at /spaces/{spaceID}/ext/ovdb/...
const ExtensionID coretypes.ExtID = "ovdb"

const (
	// GrantsCollection is the sub-collection of the OVDB space module doc holding access grants.
	GrantsCollection = "grants"

	// GitHubGrantID is the fixed ID of the GitHub grant doc: one grant per space in v1.
	GitHubGrantID = "github"

	// ServerGrantID is the fixed ID of the OVDB-server grant doc:
	// /spaces/{spaceID}/ext/ovdb/grants/server.
	ServerGrantID = "server"
)

// Environment variable names for the OpenVaultDB GitHub App credentials used by token4ovdb.
const (
	// EnvGitHubAppID is the numeric GitHub App ID of the OpenVaultDB GitHub App.
	EnvGitHubAppID = "OVDB_GITHUB_APP_ID"

	// EnvGitHubAppPrivateKey is the GitHub App private key,
	// either as raw PEM or base64-encoded PEM (base64 is required for
	// single-line env var storage, e.g. GAE app.yaml).
	EnvGitHubAppPrivateKey = "OVDB_GITHUB_APP_PRIVATE_KEY"

	// EnvGitHubOAuthClientID and EnvGitHubOAuthClientSecret are the OpenVaultDB GitHub
	// App's user-authorization (OAuth) client credentials. They are used ONLY to
	// verify that a grant caller actually controls the installation they claim —
	// the anti-confused-deputy check in SetGitHubGrant (Decision 2 of the design
	// doc). Token minting does NOT use these. When either is absent the check is
	// dormant (skipped) so the feature stays fail-open until the owner configures
	// OAuth; once BOTH are set the check becomes mandatory.
	EnvGitHubOAuthClientID     = "OVDB_GITHUB_OAUTH_CLIENT_ID"
	EnvGitHubOAuthClientSecret = "OVDB_GITHUB_OAUTH_CLIENT_SECRET"

	// EnvGitHubAppInstallURL is the selected-repository installation URL shown
	// to users. The backend appends the one-time state query parameter.
	EnvGitHubAppInstallURL = "OVDB_GITHUB_APP_INSTALL_URL"

	// EnvDeviceAuthPepper is a base64-encoded random value used to derive
	// non-enumerable Firestore lookup ids for device codes and access tokens.
	EnvDeviceAuthPepper = "OVDB_DEVICE_AUTH_PEPPER"

	// EnvDeviceAuthProxySecret authenticates the Cloudflare public facade to
	// the otherwise internal device authorization HTTP handlers.
	EnvDeviceAuthProxySecret = "OVDB_DEVICE_AUTH_PROXY_SECRET"

	// EnvDeviceAuthPublicOrigin optionally overrides the browser verification
	// origin. Production defaults to https://cloud.openvaultdb.com.
	EnvDeviceAuthPublicOrigin = "OVDB_DEVICE_AUTH_PUBLIC_ORIGIN"

	// EnvDemoEnabled is an explicit deployment kill switch. Demo control-plane
	// admission remains unavailable unless it is exactly "true".
	EnvDemoEnabled = "OVDB_DEMO_ENABLED"
	// EnvDemoControlSecret authenticates backend PUT/DELETE requests to the
	// Worker; it must never be accepted from a browser or CLI caller.
	EnvDemoControlSecret = "OVDB_DEMO_CONTROL_SECRET"
	// EnvDemoWorkerURL is the absolute HTTPS Worker control origin.
	EnvDemoWorkerURL = "OVDB_DEMO_WORKER_URL"
	// EnvDemoOriginHostSuffix constrains provisioned direct origins.
	EnvDemoOriginHostSuffix = "OVDB_DEMO_ORIGIN_HOST_SUFFIX"
)
