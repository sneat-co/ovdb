package facade4ovdb

import (
	"context"
	"errors"
	"testing"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/migrate2ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

// stubTokenProvider satisfies token4ovdb.TokenProvider.
type stubTokenProvider struct{}

func (stubTokenProvider) Token(context.Context) (string, error) { return "stub", nil }

// mockMigrationSeams redirects the engine/token/db seams so the facade can be
// tested without live GitHub, a real token minter, or a real DB. It returns a
// pointer to a flag that records whether the engine was invoked.
func mockMigrationSeams(t *testing.T) (engineCalled *bool) {
	t.Helper()
	called := false
	engineCalled = &called

	origDB := getSneatDB
	origTP := newTokenProvider
	origRA := newRepoAccess
	origSR := newSpaceReader
	origMig := migrateRun
	origVer := verifyRun
	origRec := recordVerification
	t.Cleanup(func() {
		getSneatDB = origDB
		newTokenProvider = origTP
		newRepoAccess = origRA
		newSpaceReader = origSR
		migrateRun = origMig
		verifyRun = origVer
		recordVerification = origRec
	})
	// No live DB in facade tests; the real stamp is unit-tested separately.
	recordVerification = func(context.Context, dal.DB, coretypes.SpaceID, migrate2ovdb.VerifyResult) {}

	getSneatDB = func(context.Context) (dal.DB, error) { return nil, nil }
	newTokenProvider = func(coretypes.SpaceID) (token4ovdb.TokenProvider, error) {
		return stubTokenProvider{}, nil
	}
	newRepoAccess = func(*dbo4ovdb.GitHubGrantDbo, token4ovdb.TokenProvider) (*migrate2ovdb.RepoAccess, error) {
		return &migrate2ovdb.RepoAccess{}, nil
	}
	newSpaceReader = func(dal.DB) migrate2ovdb.SpaceReader { return nil }
	migrateRun = func(_ context.Context, spaceID coretypes.SpaceID, _ migrate2ovdb.SpaceReader, _ *migrate2ovdb.RepoAccess, opts migrate2ovdb.MigrateOptions) (migrate2ovdb.MigrateResult, error) {
		called = true
		return migrate2ovdb.MigrateResult{SpaceID: spaceID, RecordsRead: 5, FilesWritten: 5, CommitSHA: "sha1"}, nil
	}
	verifyRun = func(_ context.Context, spaceID coretypes.SpaceID, _ migrate2ovdb.SpaceReader, _ *migrate2ovdb.RepoAccess) (migrate2ovdb.VerifyResult, error) {
		called = true
		return migrate2ovdb.VerifyResult{SpaceID: spaceID, InSync: true}, nil
	}
	return engineCalled
}

func TestMigrateToGitHub_success(t *testing.T) {
	tx := &fakeTx{grantExists: true, grantData: existingGrant()}
	mockWorkers(t, tx)
	engineCalled := mockMigrationSeams(t)

	resp, err := MigrateToGitHub(ctxWithUser(adminUserID), MigrateToGitHubRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if !*engineCalled {
		t.Error("expected migration engine to be invoked")
	}
	if resp.Result.FilesWritten != 5 || resp.Result.CommitSHA != "sha1" {
		t.Errorf("unexpected result: %+v", resp.Result)
	}
}

func TestMigrateToGitHub_rejectsNonAdmin(t *testing.T) {
	tx := &fakeTx{grantExists: true, grantData: existingGrant()}
	mockWorkers(t, tx)
	engineCalled := mockMigrationSeams(t)

	_, err := MigrateToGitHub(ctxWithUser(plainUserID), MigrateToGitHubRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
	})
	if !errors.Is(err, facade.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got: %v", err)
	}
	if *engineCalled {
		t.Error("engine must not run for a non-admin")
	}
}

func TestMigrateToGitHub_noGrant(t *testing.T) {
	tx := &fakeTx{grantExists: false}
	mockWorkers(t, tx)
	engineCalled := mockMigrationSeams(t)

	_, err := MigrateToGitHub(ctxWithUser(adminUserID), MigrateToGitHubRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
	})
	if err == nil {
		t.Fatal("expected error when space has no grant")
	}
	if *engineCalled {
		t.Error("engine must not run without a grant")
	}
}

func TestMigrateToGitHub_inactiveGrant(t *testing.T) {
	grant := existingGrant()
	grant.Status = dbo4ovdb.GitHubGrantStatusRevoked
	tx := &fakeTx{grantExists: true, grantData: grant}
	mockWorkers(t, tx)
	engineCalled := mockMigrationSeams(t)

	_, err := MigrateToGitHub(ctxWithUser(adminUserID), MigrateToGitHubRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
	})
	if err == nil {
		t.Fatal("expected error for a non-active grant")
	}
	if *engineCalled {
		t.Error("engine must not run for a non-active grant")
	}
}

func TestVerifyGitHub_success(t *testing.T) {
	tx := &fakeTx{grantExists: true, grantData: existingGrant()}
	mockWorkers(t, tx)
	engineCalled := mockMigrationSeams(t)

	resp, err := VerifyGitHub(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if !*engineCalled {
		t.Error("expected verify engine to be invoked")
	}
	if !resp.Result.InSync {
		t.Errorf("unexpected result: %+v", resp.Result)
	}
}

func TestVerifyGitHub_rejectsNonAdmin(t *testing.T) {
	tx := &fakeTx{grantExists: true, grantData: existingGrant()}
	mockWorkers(t, tx)
	engineCalled := mockMigrationSeams(t)

	_, err := VerifyGitHub(ctxWithUser(plainUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
	if !errors.Is(err, facade.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got: %v", err)
	}
	if *engineCalled {
		t.Error("engine must not run for a non-admin")
	}
}

// stampFakeDB supports RunReadwriteTransaction over a single fakeTx so the
// best-effort verify stamp can be exercised.
type stampFakeDB struct {
	dal.DB
	tx *fakeTx
}

func (f stampFakeDB) RunReadwriteTransaction(ctx context.Context, worker dal.RWTxWorker, _ ...dal.TransactionOption) error {
	return worker(ctx, f.tx)
}

func TestStampVerification(t *testing.T) {
	tx := &fakeTx{grantExists: true, grantData: existingGrant()}
	db := stampFakeDB{tx: tx}
	result := migrate2ovdb.VerifyResult{
		InSync:      false,
		Divergences: []migrate2ovdb.Divergence{{Path: "a"}, {Path: "b"}},
	}
	stampVerification(context.Background(), db, testSpaceID, result)
	if len(tx.setRecords) != 1 {
		t.Fatalf("expected the grant to be stamped once, got %d writes", len(tx.setRecords))
	}
	saved := tx.setRecords[0].Data().(*dbo4ovdb.GitHubGrantDbo)
	if saved.LastVerifiedAt.IsZero() {
		t.Error("expected LastVerifiedAt to be set")
	}
	if saved.LastVerifyInSync {
		t.Error("expected LastVerifyInSync=false for a divergent verify")
	}
	if saved.LastVerifyDivergences != 2 {
		t.Errorf("expected 2 divergences recorded, got %d", saved.LastVerifyDivergences)
	}
}

func TestStampVerification_noGrantNoWrite(t *testing.T) {
	tx := &fakeTx{grantExists: false}
	db := stampFakeDB{tx: tx}
	stampVerification(context.Background(), db, testSpaceID, migrate2ovdb.VerifyResult{InSync: true})
	if len(tx.setRecords) != 0 {
		t.Errorf("expected no write when there is no grant, got %d", len(tx.setRecords))
	}
}

func TestStampVerification_nilDBNoPanic(t *testing.T) {
	stampVerification(context.Background(), nil, testSpaceID, migrate2ovdb.VerifyResult{}) // must not panic
}

func TestVerifyGitHub_recordsVerification(t *testing.T) {
	tx := &fakeTx{grantExists: true, grantData: existingGrant()}
	mockWorkers(t, tx)
	mockMigrationSeams(t)

	// Capture the stamp call instead of the no-op the seam mock installs.
	var stamped *migrate2ovdb.VerifyResult
	origRec := recordVerification
	t.Cleanup(func() { recordVerification = origRec })
	recordVerification = func(_ context.Context, _ dal.DB, _ coretypes.SpaceID, r migrate2ovdb.VerifyResult) {
		stamped = &r
	}

	if _, err := VerifyGitHub(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID}); err != nil {
		t.Fatalf("VerifyGitHub: %v", err)
	}
	if stamped == nil {
		t.Fatal("expected VerifyGitHub to record the verification outcome")
	}
	if !stamped.InSync {
		t.Errorf("expected the stamped result to carry InSync=true, got %+v", stamped)
	}
}
