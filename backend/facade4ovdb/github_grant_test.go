package facade4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/dalgo/recordset"
	"github.com/dal-go/record"
	"github.com/dal-go/record/update"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dal4spaceus"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

const (
	testSpaceID = coretypes.SpaceID("space1")
	adminUserID = "admin-user"
	plainUserID = "plain-user"
)

// fakeTx is a minimal dal.ReadwriteTransaction for grant facade tests.
type fakeTx struct {
	grantExists bool
	grantData   dbo4ovdb.GitHubGrantDbo
	setRecords  []record.Record
}

func (f *fakeTx) ID() string                      { return "fake-tx" }
func (f *fakeTx) Options() dal.TransactionOptions { return nil }

func (f *fakeTx) Get(_ context.Context, r record.Record) error {
	key := r.Key()
	switch {
	case key.Collection() == const4ovdb.GrantsCollection:
		if !f.grantExists {
			r.SetError(record.ErrRecordNotFound)
			return record.ErrRecordNotFound
		}
		r.SetError(nil)
		*(r.Data().(*dbo4ovdb.GitHubGrantDbo)) = f.grantData
		return nil
	}
	r.SetError(record.ErrRecordNotFound)
	return record.ErrRecordNotFound
}

func (f *fakeTx) GetMulti(_ context.Context, _ []record.Record) error { return nil }
func (f *fakeTx) Set(_ context.Context, r record.Record) error {
	f.setRecords = append(f.setRecords, r)
	return nil
}
func (f *fakeTx) SetMulti(_ context.Context, _ []record.Record) error { return nil }
func (f *fakeTx) Insert(_ context.Context, _ record.Record, _ ...dal.InsertOption) error {
	return nil
}
func (f *fakeTx) InsertMulti(_ context.Context, _ []record.Record, _ ...dal.InsertOption) error {
	return nil
}
func (f *fakeTx) Update(_ context.Context, _ *record.Key, _ []update.Update, _ ...dal.Precondition) error {
	return nil
}
func (f *fakeTx) UpdateRecord(_ context.Context, _ record.Record, _ []update.Update, _ ...dal.Precondition) error {
	return nil
}
func (f *fakeTx) UpdateMulti(_ context.Context, _ []*record.Key, _ []update.Update, _ ...dal.Precondition) error {
	return nil
}
func (f *fakeTx) Delete(_ context.Context, _ *record.Key) error         { return nil }
func (f *fakeTx) DeleteMulti(_ context.Context, _ []*record.Key) error  { return nil }
func (f *fakeTx) Exists(_ context.Context, _ *record.Key) (bool, error) { return false, nil }
func (f *fakeTx) ExecuteQueryToRecordsReader(_ context.Context, _ dal.Query) (dal.RecordsReader, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeTx) ExecuteQueryToRecordsetReader(_ context.Context, _ dal.Query, _ ...recordset.Option) (dal.RecordsetReader, error) {
	return nil, errors.New("not implemented")
}

func newParams(userID string) *dal4ovdb.OvdbSpaceWorkerParams {
	spaceWorkerParams := dal4spaceus.NewSpaceWorkerParams(facade.NewUserContext(userID), testSpaceID)
	return dal4spaceus.NewSpaceModuleWorkerParams(const4ovdb.ExtensionID, spaceWorkerParams, new(dbo4ovdb.OvdbSpaceDbo))
}

// mockWorkers redirects the facade seams at the given fakeTx and returns a restore func.
func mockWorkers(t *testing.T, tx *fakeTx) {
	t.Helper()
	mockSpaceMembershipResolver(t)
	originalRW := runOvdbSpaceWorker
	originalRO := runReadonlyOvdbSpaceWorker
	t.Cleanup(func() {
		runOvdbSpaceWorker = originalRW
		runReadonlyOvdbSpaceWorker = originalRO
	})
	runOvdbSpaceWorker = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest, worker dal4ovdb.OvdbModuleWorker) error {
		return worker(ctx, tx, newParams(ctx.User().GetUserID()))
	}
	runReadonlyOvdbSpaceWorker = func(ctx context.Context, userCtx facade.UserContext, request dto4spaceus.SpaceRequest, worker func(ctx context.Context, tx dal.ReadTransaction, params *dal4ovdb.OvdbSpaceWorkerParams) error) error {
		return worker(ctx, tx, newParams(userCtx.GetUserID()))
	}
}

func existingGrant() dbo4ovdb.GitHubGrantDbo {
	var grant dbo4ovdb.GitHubGrantDbo
	grant.InstallationID = 111
	grant.Repo = "old-owner/old-repo"
	grant.Branch = "main"
	grant.Status = dbo4ovdb.GitHubGrantStatusActive
	grant.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	grant.CreatedBy = "creator-user"
	return grant
}

func ctxWithUser(userID string) facade.ContextWithUser {
	return facade.NewContextWithUserID(context.Background(), userID)
}

func TestGetGitHubGrant(t *testing.T) {
	t.Run("returns grant", func(t *testing.T) {
		tx := &fakeTx{grantExists: true, grantData: existingGrant()}
		mockWorkers(t, tx)
		response, err := GetGitHubGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if response.Grant == nil || response.Grant.InstallationID != 111 {
			t.Errorf("unexpected response: %+v", response)
		}
	})
	t.Run("returns nil grant if none", func(t *testing.T) {
		tx := &fakeTx{grantExists: false}
		mockWorkers(t, tx)
		response, err := GetGitHubGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if response.Grant != nil {
			t.Errorf("expected nil grant, got: %+v", response.Grant)
		}
	})
	t.Run("rejects non-admin", func(t *testing.T) {
		tx := &fakeTx{grantExists: true, grantData: existingGrant()}
		mockWorkers(t, tx)
		_, err := GetGitHubGrant(ctxWithUser(plainUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if !errors.Is(err, facade.ErrForbidden) {
			t.Fatalf("expected ErrForbidden, got: %v", err)
		}
	})
	t.Run("rejects missing spaceID", func(t *testing.T) {
		tx := &fakeTx{}
		mockWorkers(t, tx)
		if _, err := GetGitHubGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{}); err == nil {
			t.Fatal("expected validation error")
		}
	})
}

func TestRevokeGitHubGrant(t *testing.T) {
	t.Run("revokes active grant", func(t *testing.T) {
		existing := existingGrant()
		existing.AutoSave = true
		tx := &fakeTx{grantExists: true, grantData: existing}
		mockWorkers(t, tx)
		response, err := RevokeGitHubGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if response.Grant.Status != dbo4ovdb.GitHubGrantStatusRevoked {
			t.Errorf("expected status revoked, got %q", response.Grant.Status)
		}
		if response.Grant.AutoSave {
			t.Error("expected revoke to turn autoSave off")
		}
		if response.Grant.UpdatedBy != adminUserID {
			t.Errorf("expected updatedBy=%q, got %q", adminUserID, response.Grant.UpdatedBy)
		}
		if len(tx.setRecords) != 1 {
			t.Errorf("expected 1 saved record, got %d", len(tx.setRecords))
		}
	})
	t.Run("errors if no grant", func(t *testing.T) {
		tx := &fakeTx{grantExists: false}
		mockWorkers(t, tx)
		if _, err := RevokeGitHubGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID}); err == nil {
			t.Fatal("expected error for missing grant")
		}
	})
	t.Run("rejects non-admin", func(t *testing.T) {
		tx := &fakeTx{grantExists: true, grantData: existingGrant()}
		mockWorkers(t, tx)
		_, err := RevokeGitHubGrant(ctxWithUser(plainUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if !errors.Is(err, facade.ErrForbidden) {
			t.Fatalf("expected ErrForbidden, got: %v", err)
		}
	})
}
