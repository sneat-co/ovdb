package facade4ovdb

// install_verification.go holds the default implementation behind the
// verifyInstallationControl seam: the anti-confused-deputy binding check of
// "Decision 2" (backstage/docs/roadmaps/ovdb-access-tokens-grants.md).
//
// It needs the Sneat GitHub App's OAuth client credentials
// (OVDB_GITHUB_OAUTH_CLIENT_ID / _SECRET): the caller must supply a valid
// install-callback OAuth code that proves they control the claimed installation +
// repo, or the write is refused. A host without the credentials cannot check, so it
// refuses every new connection. Grants that already exist do not need them.

import (
	"context"
	"errors"
	"fmt"

	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-go-core/facade"
)

// errInstallationCheckNotConfigured is the refusal of a host without the OAuth
// client credentials, to connect a repository and to refresh a connection. Space
// admins see the text; do not return it to anyone else.
var errInstallationCheckNotConfigured = fmt.Errorf("GitHub repository connections are not available: this server cannot check who controls "+
	"a GitHub App installation because %s and %s are not set; trying again will not help until the server operator sets both",
	const4ovdb.EnvGitHubOAuthClientID, const4ovdb.EnvGitHubOAuthClientSecret)

func defaultVerifyInstallationControl(ctx context.Context, code string, installationID int64, repo string) error {
	verifier, err := token4ovdb.NewInstallationVerifierFromEnv()
	if err != nil {
		// Half-configured OAuth (one env var set, the other missing) — fail closed
		// rather than silently behaving as if the check were off.
		return fmt.Errorf("OVDB install verification is misconfigured: %w", err)
	}
	if verifier == nil {
		return errInstallationCheckNotConfigured
	}
	return verifyInstallation(ctx, verifier, code, installationID, repo)
}

type installationVerifier interface {
	VerifyUserControlsInstallation(ctx context.Context, code string, installationID int64, repo string) error
}

func verifyInstallation(ctx context.Context, verifier installationVerifier, code string, installationID int64, repo string) error {
	if code == "" {
		return fmt.Errorf("%w: an install authorization code is required to bind a GitHub grant", facade.ErrBadRequest)
	}
	if err := verifier.VerifyUserControlsInstallation(ctx, code, installationID, repo); err != nil {
		if errors.Is(err, token4ovdb.ErrInstallationNotControlled) {
			return fmt.Errorf("%w: %v", facade.ErrForbidden, err)
		}
		// A transient/network/parse error is not proof either way — refuse the bind
		// rather than trusting an unverified client-supplied installation ID.
		return fmt.Errorf("failed to verify control of GitHub installation %d: %w", installationID, err)
	}
	return nil
}
