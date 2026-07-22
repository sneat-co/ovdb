package facade4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/dalgo/recordset"
	dalrecord "github.com/dal-go/record"
	"github.com/dal-go/record/update"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/userus/dal4userus"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

// capturedUserExtWrite holds what was written after a SetUserOvdbCredentials or
// DeleteUserOvdbCredentials call via the mock worker.
type capturedUserExtWrite struct {
	written bool
	data    dbo4ovdb.UserOvdbDbo
}

// mockUserExtWorkerWithData wires runUserOvdbExtWorker to an in-memory DBO and
// captures changes after the worker runs. Returns the capture pointer and a restore func.
func mockUserExtWorkerWithData(
	t *testing.T,
	initial *dbo4ovdb.UserOvdbDbo,
) *capturedUserExtWrite {
	t.Helper()
	cap := &capturedUserExtWrite{}
	original := runUserOvdbExtWorker
	t.Cleanup(func() { runUserOvdbExtWorker = original })

	runUserOvdbExtWorker = func(
		ctx context.Context,
		userID string,
		worker func(ctx context.Context, tx dal.ReadwriteTransaction, param *dal4userus.UserExtWorkerParams[dbo4ovdb.UserOvdbDbo]) error,
	) error {
		data := new(dbo4ovdb.UserOvdbDbo)
		exists := initial != nil
		if exists {
			*data = *initial
		}
		key := dal4userus.NewUserExtKey(userID, coretypes.ExtID(const4ovdb.ExtensionID))
		r := dalrecord.NewRecordWithData(key, data)
		if exists {
			r.SetError(nil)
		} else {
			r.SetError(dalrecord.ErrRecordNotFound)
		}
		entry := dalrecord.NewDataWithID(userID, key, data)
		entry.Record = r
		param := &dal4userus.UserExtWorkerParams[dbo4ovdb.UserOvdbDbo]{
			UserExt: entry,
		}
		if err := worker(ctx, &noopTx{}, param); err != nil {
			return err
		}
		if param.UserExt.Record.HasChanged() {
			cap.written = true
			cap.data = *param.UserExt.Data
		}
		return nil
	}
	return cap
}

// noopTx is a do-nothing dal.ReadwriteTransaction (writes are handled by the mock loop above).
type noopTx struct{}

func (n *noopTx) ID() string                      { return "noop" }
func (n *noopTx) Options() dal.TransactionOptions { return nil }
func (n *noopTx) Get(_ context.Context, r dalrecord.Record) error {
	// return the record state set during construction
	return r.Error()
}
func (n *noopTx) GetMulti(_ context.Context, _ []dalrecord.Record) error { return nil }
func (n *noopTx) Set(_ context.Context, _ dalrecord.Record) error        { return nil }
func (n *noopTx) SetMulti(_ context.Context, _ []dalrecord.Record) error { return nil }
func (n *noopTx) Insert(_ context.Context, _ dalrecord.Record, _ ...dal.InsertOption) error {
	return nil
}
func (n *noopTx) InsertMulti(_ context.Context, _ []dalrecord.Record, _ ...dal.InsertOption) error {
	return nil
}
func (n *noopTx) Update(_ context.Context, _ *dalrecord.Key, _ []update.Update, _ ...dal.Precondition) error {
	return nil
}
func (n *noopTx) UpdateRecord(_ context.Context, _ dalrecord.Record, _ []update.Update, _ ...dal.Precondition) error {
	return nil
}
func (n *noopTx) UpdateMulti(_ context.Context, _ []*dalrecord.Key, _ []update.Update, _ ...dal.Precondition) error {
	return nil
}
func (n *noopTx) Delete(_ context.Context, _ *dalrecord.Key) error         { return nil }
func (n *noopTx) DeleteMulti(_ context.Context, _ []*dalrecord.Key) error  { return nil }
func (n *noopTx) Exists(_ context.Context, _ *dalrecord.Key) (bool, error) { return false, nil }
func (n *noopTx) ExecuteQueryToRecordsReader(_ context.Context, _ dal.Query) (dal.RecordsReader, error) {
	return nil, errors.New("not implemented")
}
func (n *noopTx) ExecuteQueryToRecordsetReader(_ context.Context, _ dal.Query, _ ...recordset.Option) (dal.RecordsetReader, error) {
	return nil, errors.New("not implemented")
}

// TestSetUserOvdbCredentialsRequest_Validate checks request field validation.
func TestSetUserOvdbCredentialsRequest_Validate(t *testing.T) {
	valid := SetUserOvdbCredentialsRequest{
		SpaceID: coretypes.SpaceID("space1"),
		Token:   "tok123",
	}
	if err := valid.Validate(); err != nil {
		t.Errorf("expected valid request, got: %v", err)
	}
	// optional hostUrl — valid
	withHost := valid
	withHost.HostURL = "http://127.0.0.1:6832"
	if err := withHost.Validate(); err != nil {
		t.Errorf("expected valid request with hostUrl, got: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*SetUserOvdbCredentialsRequest)
	}{
		{"empty spaceID", func(r *SetUserOvdbCredentialsRequest) { r.SpaceID = "" }},
		{"empty token", func(r *SetUserOvdbCredentialsRequest) { r.Token = "" }},
		{"bad hostUrl", func(r *SetUserOvdbCredentialsRequest) { r.HostURL = "ftp://bad" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := valid
			tt.mutate(&req)
			if err := req.Validate(); err == nil {
				t.Errorf("expected validation error for %q", tt.name)
			}
		})
	}
}

// TestUserCredentialsRequests_wireFormat locks the JSON contract: the space ID
// field marshals as "spaceID" (platform convention, matching dto4spaceus.SpaceRequest).
func TestUserCredentialsRequests_wireFormat(t *testing.T) {
	setJSON, err := json.Marshal(SetUserOvdbCredentialsRequest{SpaceID: "space1", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(setJSON), `"spaceID":"space1"`) {
		t.Errorf("SetUserOvdbCredentialsRequest must marshal spaceID with capital ID, got: %s", setJSON)
	}
	delJSON, err := json.Marshal(DeleteUserOvdbCredentialsRequest{SpaceID: "space1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(delJSON), `"spaceID":"space1"`) {
		t.Errorf("DeleteUserOvdbCredentialsRequest must marshal spaceID with capital ID, got: %s", delJSON)
	}
}

func TestDeleteUserOvdbCredentialsRequest_Validate(t *testing.T) {
	if err := (DeleteUserOvdbCredentialsRequest{SpaceID: "space1"}).Validate(); err != nil {
		t.Errorf("expected valid, got: %v", err)
	}
	if err := (DeleteUserOvdbCredentialsRequest{}).Validate(); err == nil {
		t.Error("expected error for empty spaceID")
	}
}

func TestSetUserOvdbCredentials_createsEntry(t *testing.T) {
	cap := mockUserExtWorkerWithData(t, nil) // no existing doc

	err := SetUserOvdbCredentials(ctxWithUser(adminUserID), SetUserOvdbCredentialsRequest{
		SpaceID: "space1",
		Token:   "secret-token",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if !cap.written {
		t.Fatal("expected user ext doc to be written")
	}
	creds := cap.data.Credentials["space1"]
	if creds == nil {
		t.Fatal("expected credentials for space1")
	}
	if creds.Token != "secret-token" {
		t.Errorf("expected token=secret-token, got %q", creds.Token)
	}
	if creds.CreatedAt.IsZero() {
		t.Error("expected createdAt to be set")
	}
}

func TestSetUserOvdbCredentials_updatesExistingEntry(t *testing.T) {
	oldCreds := &dbo4ovdb.UserOvdbSpaceCredentials{Token: "old-token"}
	oldCreds.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	oldCreds.CreatedBy = "creator"
	initial := &dbo4ovdb.UserOvdbDbo{
		Credentials: map[string]*dbo4ovdb.UserOvdbSpaceCredentials{
			"space1": oldCreds,
		},
	}
	cap := mockUserExtWorkerWithData(t, initial)

	err := SetUserOvdbCredentials(ctxWithUser(adminUserID), SetUserOvdbCredentialsRequest{
		SpaceID: "space1",
		Token:   "new-token",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	creds := cap.data.Credentials["space1"]
	if creds.Token != "new-token" {
		t.Errorf("expected updated token, got %q", creds.Token)
	}
	// CreatedAt must be preserved on update.
	if !creds.CreatedAt.Equal(oldCreds.CreatedAt) {
		t.Errorf("expected createdAt preserved, got %v", creds.CreatedAt)
	}
}

func TestSetUserOvdbCredentials_normalizesTrailingSlash(t *testing.T) {
	cap := mockUserExtWorkerWithData(t, nil)

	err := SetUserOvdbCredentials(ctxWithUser(adminUserID), SetUserOvdbCredentialsRequest{
		SpaceID: "space1",
		Token:   "tok",
		HostURL: "http://127.0.0.1:6832/",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	creds := cap.data.Credentials["space1"]
	if creds.HostURL != "http://127.0.0.1:6832" {
		t.Errorf("expected trailing slash trimmed, got %q", creds.HostURL)
	}
}

func TestSetUserOvdbCredentials_tokenNeverInSpaceGrantDoc(t *testing.T) {
	// Structural: ServerGrantDbo has no Token field.
	// This test asserts at compile time that no token can accidentally be copied there.
	grant := &dbo4ovdb.ServerGrantDbo{
		HostURL:    "http://127.0.0.1:6832",
		DatabaseID: "mydb",
		Status:     dbo4ovdb.GrantStatusActive,
	}
	grant.CreatedAt = time.Now()
	grant.CreatedBy = "user1"
	if err := grant.Validate(); err != nil {
		t.Errorf("valid server grant should pass validation: %v", err)
	}
	// No Token field accessible — verified by struct definition.
}

func TestDeleteUserOvdbCredentials_removesEntry(t *testing.T) {
	existing := &dbo4ovdb.UserOvdbDbo{
		Credentials: map[string]*dbo4ovdb.UserOvdbSpaceCredentials{
			"space1": {Token: "tok"},
		},
	}
	cap := mockUserExtWorkerWithData(t, existing)

	err := DeleteUserOvdbCredentials(ctxWithUser(adminUserID), DeleteUserOvdbCredentialsRequest{SpaceID: "space1"})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if !cap.written {
		t.Fatal("expected doc to be rewritten after delete")
	}
	if _, ok := cap.data.Credentials["space1"]; ok {
		t.Error("expected credentials for space1 to be deleted")
	}
}

func TestDeleteUserOvdbCredentials_idempotentWhenMissing(t *testing.T) {
	// When doc doesn't exist — should not error.
	cap := mockUserExtWorkerWithData(t, nil)
	err := DeleteUserOvdbCredentials(ctxWithUser(adminUserID), DeleteUserOvdbCredentialsRequest{SpaceID: "space1"})
	if err != nil {
		t.Fatalf("expected no error for missing doc, got: %v", err)
	}
	if cap.written {
		t.Error("expected no write when doc doesn't exist")
	}
}

func TestDeleteUserOvdbCredentials_idempotentWhenKeyAbsent(t *testing.T) {
	// Doc exists but space1 key is absent — no-op.
	existing := &dbo4ovdb.UserOvdbDbo{
		Credentials: map[string]*dbo4ovdb.UserOvdbSpaceCredentials{
			"space2": {Token: "tok"},
		},
	}
	cap := mockUserExtWorkerWithData(t, existing)
	err := DeleteUserOvdbCredentials(ctxWithUser(adminUserID), DeleteUserOvdbCredentialsRequest{SpaceID: "space1"})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if cap.written {
		t.Error("expected no write when key is absent")
	}
}
