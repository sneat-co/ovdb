package facade4ovdb

// seams.go defines package-level vars used as seams for testing.
// Tests override these vars to bypass the real DB runner.

import (
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
)

// runOvdbSpaceWorker is a seam for testing: replaces dal4ovdb.RunOvdbSpaceWorker.
var runOvdbSpaceWorker = dal4ovdb.RunOvdbSpaceWorker

// runReadonlyOvdbSpaceWorker is a seam for testing: replaces dal4ovdb.RunReadonlyOvdbSpaceWorker.
var runReadonlyOvdbSpaceWorker = dal4ovdb.RunReadonlyOvdbSpaceWorker

// recordVerification is a seam for testing: replaces the real best-effort verify
// stamp so facade tests need no live DB. Overridden in migration_test.
var recordVerification = stampVerification

// verifyInstallationControl is a seam for the anti-confused-deputy binding check
// (Decision 2). It proves the SetGitHubGrant caller controls the claimed
// installation + repo before the grant is written. Defaults to the env-configured
// GitHub OAuth check, which is dormant (returns nil) until the OAuth client
// credentials are set. Tests override this var to assert it gates the write without
// making a network call.
var verifyInstallationControl = defaultVerifyInstallationControl
