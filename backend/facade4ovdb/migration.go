package facade4ovdb

import (
	"context"
	"fmt"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/migrate2ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

// Seams for testing: overridden in facade tests so that the OVDB migration/verify
// endpoints can be exercised without live GitHub or a real token minter.
var (
	getSneatDB       = facade.GetSneatDB
	newTokenProvider = token4ovdb.Provider
	newRepoAccess    = migrate2ovdb.NewRepoAccessFromGrant
	newSpaceReader   = func(db dal.DB) migrate2ovdb.SpaceReader {
		return migrate2ovdb.NewFirestoreSpaceReader(db, nil)
	}
	migrateRun = migrate2ovdb.Migrate
	verifyRun  = migrate2ovdb.Verify
)

// MigrateToGitHubRequest asks to migrate a space's Firestore data into its
// granted GitHub repo.
type MigrateToGitHubRequest struct {
	dto4spaceus.SpaceRequest
	// DryRun reads + encodes but does not commit to GitHub.
	DryRun bool `json:"dryRun,omitempty"`
}

// MigrateToGitHubResponse wraps the migration summary.
type MigrateToGitHubResponse struct {
	Result migrate2ovdb.MigrateResult `json:"result"`
}

// VerifyGitHubResponse wraps the verify summary.
type VerifyGitHubResponse struct {
	Result migrate2ovdb.VerifyResult `json:"result"`
}

// authorizeAndLoadGrant checks the current user is a space admin (reusing the
// same authz as the grant CRUD endpoints) and returns the space's active
// GitHub grant. It errors if there is no grant or the grant is not active.
func authorizeAndLoadGrant(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (*dbo4ovdb.GitHubGrantDbo, error) {
	var grantData *dbo4ovdb.GitHubGrantDbo
	err := runReadonlyOvdbSpaceWorker(ctx, ctx.User(), request,
		func(ctx context.Context, tx dal.ReadTransaction, params *dal4ovdb.OvdbSpaceWorkerParams) (err error) {
			if err = checkUserIsSpaceAdmin(ctx, tx, request.SpaceID, params.UserID()); err != nil {
				return err
			}
			grant := dal4ovdb.NewGitHubGrantEntry(request.SpaceID)
			if err = tx.Get(ctx, grant.Record); err != nil {
				if record.IsNotFound(err) {
					return fmt.Errorf("%w: space has no OVDB GitHub grant — connect a repo first", facade.ErrBadRequest)
				}
				return fmt.Errorf("failed to get GitHub grant record: %w", err)
			}
			if grant.Data.Status != dbo4ovdb.GitHubGrantStatusActive {
				return fmt.Errorf("%w: OVDB GitHub grant is not active (status=%s)", facade.ErrBadRequest, grant.Data.Status)
			}
			grantData = grant.Data
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	return grantData, nil
}

// buildRepoAccess mints a token provider for the space and builds authenticated
// GitHub repo access from the grant.
func buildRepoAccess(spaceID coretypes.SpaceID, grant *dbo4ovdb.GitHubGrantDbo) (*migrate2ovdb.RepoAccess, error) {
	tokenProvider, err := newTokenProvider(spaceID)
	if err != nil {
		return nil, fmt.Errorf("failed to build OVDB token provider: %w", err)
	}
	access, err := newRepoAccess(grant, tokenProvider)
	if err != nil {
		return nil, fmt.Errorf("failed to build GitHub repo access: %w", err)
	}
	return access, nil
}

// MigrateToGitHub migrates a space's Firestore data into its granted GitHub
// repo. Space admins only.
//
// TODO(ovdb): this runs synchronously in the request. For large spaces move it
// behind the existing Cloud Tasks delayer (async) and return a job handle.
func MigrateToGitHub(ctx facade.ContextWithUser, request MigrateToGitHubRequest) (response MigrateToGitHubResponse, err error) {
	if err = request.Validate(); err != nil {
		return response, err
	}
	grant, err := authorizeAndLoadGrant(ctx, request.SpaceRequest)
	if err != nil {
		return response, err
	}
	access, err := buildRepoAccess(request.SpaceID, grant)
	if err != nil {
		return response, err
	}
	db, err := getSneatDB(ctx)
	if err != nil {
		return response, fmt.Errorf("failed to get sneat db: %w", err)
	}
	result, err := migrateRun(ctx, request.SpaceID, newSpaceReader(db), access, migrate2ovdb.MigrateOptions{DryRun: request.DryRun})
	if err != nil {
		return response, err
	}
	response.Result = result
	return response, nil
}

// VerifyGitHub compares a space's Firestore data against its granted GitHub repo
// and reports divergences (read-only). Space admins only.
func VerifyGitHub(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (response VerifyGitHubResponse, err error) {
	if err = request.Validate(); err != nil {
		return response, err
	}
	grant, err := authorizeAndLoadGrant(ctx, request)
	if err != nil {
		return response, err
	}
	access, err := buildRepoAccess(request.SpaceID, grant)
	if err != nil {
		return response, err
	}
	db, err := getSneatDB(ctx)
	if err != nil {
		return response, fmt.Errorf("failed to get sneat db: %w", err)
	}
	result, err := verifyRun(ctx, request.SpaceID, newSpaceReader(db), access)
	if err != nil {
		return response, err
	}
	// Best-effort mirror-consistency stamp (Decision 2 "lastVerifiedAt"): records
	// when we last checked Firestore against GitHub and whether it was in sync, so
	// the storage-settings UI can show it without re-running. Never fails the verify.
	recordVerification(ctx, db, request.SpaceID, result)
	response.Result = result
	return response, nil
}

// stampVerification best-effort records the outcome of a verify onto the space's
// GitHub grant (LastVerifiedAt / in-sync / divergence count). It swallows its own
// errors — the verify result is already computed and returned regardless — and
// only stamps an existing grant (it never creates one).
func stampVerification(ctx context.Context, db dal.DB, spaceID coretypes.SpaceID, result migrate2ovdb.VerifyResult) {
	if db == nil {
		return
	}
	_ = db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		grant := dal4ovdb.NewGitHubGrantEntry(spaceID)
		if err := tx.Get(ctx, grant.Record); err != nil {
			return err // includes not-found: nothing to stamp
		}
		grant.Data.LastVerifiedAt = time.Now()
		grant.Data.LastVerifyInSync = result.InSync
		grant.Data.LastVerifyDivergences = len(result.Divergences)
		return tx.Set(ctx, grant.Record)
	})
}
