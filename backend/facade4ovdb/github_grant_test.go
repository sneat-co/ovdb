package facade4ovdb

import (
	"context"
	"errors"
	"fmt"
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

func TestSetGitHubGrantRequest_Validate(t *testing.T) {
	valid := SetGitHubGrantRequest{
		SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		InstallationID: 42,
		Repo:           "owner/repo",
	}
	if err := valid.Validate(); err != nil {
		t.Errorf("expected valid request, got: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(r *SetGitHubGrantRequest)
	}{
		{"missing spaceID", func(r *SetGitHubGrantRequest) { r.SpaceID = "" }},
		{"zero installationID", func(r *SetGitHubGrantRequest) { r.InstallationID = 0 }},
		{"bad repo", func(r *SetGitHubGrantRequest) { r.Repo = "not-a-repo" }},
		{"branch with spaces", func(r *SetGitHubGrantRequest) { r.Branch = " main " }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := valid
			tt.mutate(&request)
			if err := request.Validate(); err == nil {
				t.Errorf("expected validation error for %q", tt.name)
			}
		})
	}
}

func TestSetGitHubGrant_createsNewGrant(t *testing.T) {
	tx := &fakeTx{grantExists: false}
	mockWorkers(t, tx)
	mockVerify(t, nil)

	response, err := SetGitHubGrant(ctxWithUser(adminUserID), SetGitHubGrantRequest{
		SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		InstallationID: 42,
		Repo:           "owner/repo",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if len(tx.setRecords) != 1 {
		t.Fatalf("expected 1 saved record, got %d", len(tx.setRecords))
	}
	grant := response.Grant
	if grant == nil {
		t.Fatal("expected grant in response")
	}
	if grant.InstallationID != 42 || grant.Repo != "owner/repo" {
		t.Errorf("unexpected grant: %+v", grant)
	}
	if grant.Branch != DefaultBranch {
		t.Errorf("expected default branch %q, got %q", DefaultBranch, grant.Branch)
	}
	if grant.Status != dbo4ovdb.GitHubGrantStatusActive {
		t.Errorf("expected status active, got %q", grant.Status)
	}
	if grant.CreatedBy != adminUserID || grant.UpdatedBy != adminUserID {
		t.Errorf("expected audit fields set to %q, got createdBy=%q updatedBy=%q", adminUserID, grant.CreatedBy, grant.UpdatedBy)
	}
	if grant.CreatedAt.IsZero() || grant.UpdatedAt.IsZero() {
		t.Error("expected createdAt & updatedAt to be set")
	}
}

func TestSetGitHubGrant_updatesExistingGrant(t *testing.T) {
	tx := &fakeTx{grantExists: true, grantData: existingGrant()}
	mockWorkers(t, tx)
	mockVerify(t, nil)

	response, err := SetGitHubGrant(ctxWithUser(adminUserID), SetGitHubGrantRequest{
		SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		InstallationID: 222,
		Repo:           "new-owner/new-repo",
		Branch:         "develop",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	grant := response.Grant
	if grant.CreatedBy != "creator-user" {
		t.Errorf("expected original createdBy preserved, got %q", grant.CreatedBy)
	}
	if grant.UpdatedBy != adminUserID {
		t.Errorf("expected updatedBy=%q, got %q", adminUserID, grant.UpdatedBy)
	}
	if grant.InstallationID != 222 || grant.Repo != "new-owner/new-repo" || grant.Branch != "develop" {
		t.Errorf("unexpected grant: %+v", grant)
	}
}

func TestSetGitHubGrant_rejectsNonAdmin(t *testing.T) {
	tx := &fakeTx{}
	mockWorkers(t, tx)

	_, err := SetGitHubGrant(ctxWithUser(plainUserID), SetGitHubGrantRequest{
		SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		InstallationID: 42,
		Repo:           "owner/repo",
	})
	if !errors.Is(err, facade.ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got: %v", err)
	}
	if len(tx.setRecords) != 0 {
		t.Errorf("expected no saved records, got %d", len(tx.setRecords))
	}
}

func TestSetGitHubGrant_invalidRequestDoesNotHitWorker(t *testing.T) {
	tx := &fakeTx{}
	mockWorkers(t, tx)
	_, err := SetGitHubGrant(ctxWithUser(adminUserID), SetGitHubGrantRequest{
		SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		InstallationID: 0, // invalid
		Repo:           "owner/repo",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
	if len(tx.setRecords) != 0 {
		t.Errorf("expected no saved records, got %d", len(tx.setRecords))
	}
}

// mockVerify overrides the install-control seam and records the args it was called
// with, returning retErr. Restores the original on cleanup.
func mockVerify(t *testing.T, retErr error) *struct {
	called         bool
	code           string
	installationID int64
	repo           string
} {
	t.Helper()
	capture := &struct {
		called         bool
		code           string
		installationID int64
		repo           string
	}{}
	orig := verifyInstallationControl
	t.Cleanup(func() { verifyInstallationControl = orig })
	verifyInstallationControl = func(_ context.Context, code string, installationID int64, repo string) error {
		capture.called = true
		capture.code = code
		capture.installationID = installationID
		capture.repo = repo
		return retErr
	}
	return capture
}

// A failed anti-confused-deputy check must block the grant write entirely.
func TestSetGitHubGrant_verificationFailureBlocksWrite(t *testing.T) {
	tx := &fakeTx{grantExists: false}
	mockWorkers(t, tx)
	capture := mockVerify(t, fmt.Errorf("%w: installation 42", facade.ErrForbidden))

	_, err := SetGitHubGrant(ctxWithUser(adminUserID), SetGitHubGrantRequest{
		SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		InstallationID: 42,
		Repo:           "owner/repo",
		Code:           "install-code",
	})
	if !errors.Is(err, facade.ErrForbidden) {
		t.Fatalf("expected ErrForbidden from verification, got: %v", err)
	}
	if !capture.called {
		t.Fatal("expected verifyInstallationControl to be called")
	}
	if len(tx.setRecords) != 0 {
		t.Errorf("expected NO saved records when verification fails, got %d", len(tx.setRecords))
	}
}

// A non-admin is refused before their code is spent on a check.
func TestSetGitHubGrant_nonAdminSkipsVerification(t *testing.T) {
	mockWorkers(t, &fakeTx{})
	capture := mockVerify(t, nil)
	_, err := SetGitHubGrant(ctxWithUser(plainUserID), SetGitHubGrantRequest{
		SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		InstallationID: 42,
		Repo:           "owner/repo",
	})
	if !errors.Is(err, facade.ErrForbidden) || capture.called {
		t.Fatalf("want ErrForbidden before verification, got err=%v, verified=%v", err, capture.called)
	}
}

// The check must receive exactly the client-supplied installationID, repo and code,
// and on success the grant is written.
func TestSetGitHubGrant_verificationReceivesRequestAndPassesThrough(t *testing.T) {
	tx := &fakeTx{grantExists: false}
	mockWorkers(t, tx)
	capture := mockVerify(t, nil)

	_, err := SetGitHubGrant(ctxWithUser(adminUserID), SetGitHubGrantRequest{
		SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		InstallationID: 777,
		Repo:           "owner/repo",
		Code:           "the-callback-code",
	})
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	if capture.installationID != 777 || capture.repo != "owner/repo" || capture.code != "the-callback-code" {
		t.Errorf("verify got wrong args: %+v", capture)
	}
	if len(tx.setRecords) != 1 {
		t.Errorf("expected the grant to be written on success, got %d records", len(tx.setRecords))
	}
}

// An invalid request is rejected before verification (no external call for malformed
// input).
func TestSetGitHubGrant_invalidRequestSkipsVerification(t *testing.T) {
	tx := &fakeTx{}
	mockWorkers(t, tx)
	capture := mockVerify(t, nil)

	_, err := SetGitHubGrant(ctxWithUser(adminUserID), SetGitHubGrantRequest{
		SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		InstallationID: 0, // invalid
		Repo:           "owner/repo",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
	if capture.called {
		t.Error("verification must not run for an invalid request")
	}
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
		tx := &fakeTx{grantExists: true, grantData: existingGrant()}
		mockWorkers(t, tx)
		response, err := RevokeGitHubGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if response.Grant.Status != dbo4ovdb.GitHubGrantStatusRevoked {
			t.Errorf("expected status revoked, got %q", response.Grant.Status)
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
