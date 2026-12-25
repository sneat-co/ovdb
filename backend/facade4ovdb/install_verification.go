package facade4ovdb

// install_verification.go holds the default implementation behind the
// verifyInstallationControl seam: the anti-confused-deputy binding check of
// "Decision 2" (backstage/docs/roadmaps/ovdb-access-tokens-grants.md).
//
// It is dormant until the owner configures the Sneat GitHub App's OAuth client
// credentials (OVDB_GITHUB_OAUTH_CLIENT_ID / _SECRET). Until then a grant is written
// on the admin check alone (the pre-hardening behavior); once configured, the caller
// must supply a valid install-callback OAuth code that proves they control the
// claimed installation + repo, or the write is refused.

import (
	"context"
	"errors"
	"fmt"

	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/strongo/logus"
)

func defaultVerifyInstallationControl(ctx context.Context, code string, installationID int64, repo string) error {
	verifier, err := token4ovdb.NewInstallationVerifierFromEnv()
	if err != nil {
		// Half-configured OAuth (one env var set, the other missing) — fail closed
		// rather than silently behaving as if the check were off.
		return fmt.Errorf("OVDB install verification is misconfigured: %w", err)
	}
	if verifier == nil {
		// Dormant: OAuth client credentials not configured yet. Fail open (write the
		// grant on the admin check alone), but log so the gap is visible in prod.
		logus.Warningf(ctx, "OVDB: install-control verification skipped (OAuth client credentials not configured); "+
			"grant for installation %d bound on the admin check alone", installationID)
		return nil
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
