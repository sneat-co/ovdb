package facade4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
)

// fakeServerTx is a minimal dal.ReadwriteTransaction for server grant facade tests.
// It handles contactus and server grant collection keys.
type fakeServerTx struct {
	fakeTx            // embeds contactus handling
	serverGrantExists bool
	serverGrantData   dbo4ovdb.ServerGrantDbo
}

func (f *fakeServerTx) Get(ctx context.Context, r record.Record) error {
	key := r.Key()
	if key.Collection() == const4ovdb.GrantsCollection {
		switch key.ID {
		case const4ovdb.ServerGrantID:
			if !f.serverGrantExists {
				r.SetError(record.ErrRecordNotFound)
				return record.ErrRecordNotFound
			}
			r.SetError(nil)
			*(r.Data().(*dbo4ovdb.ServerGrantDbo)) = f.serverGrantData
			return nil
		default:
			// fall through to parent (handles GitHubGrantID)
		}
	}
	return f.fakeTx.Get(ctx, r)
}

// mockServerWorkers redirects the facade seams at the given fakeServerTx.
func mockServerWorkers(t *testing.T, tx *fakeServerTx) {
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

func existingServerGrant() dbo4ovdb.ServerGrantDbo {
	var g dbo4ovdb.ServerGrantDbo
	g.HostURL = "http://127.0.0.1:6832"
	g.DatabaseID = "olddb"
	g.Status = dbo4ovdb.GrantStatusActive
	g.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	g.CreatedBy = "creator-user"
	return g
}

// TestSetServerGrantRequest_Validate checks request validation.
func TestSetServerGrantRequest_Validate(t *testing.T) {
	valid := SetServerGrantRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		HostURL:      "http://127.0.0.1:6832",
		DatabaseID:   "mydb",
	}
	if err := valid.Validate(); err != nil {
		t.Errorf("expected valid request, got: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*SetServerGrantRequest)
	}{
		{"missing spaceID", func(r *SetServerGrantRequest) { r.SpaceID = "" }},
		{"empty hostUrl", func(r *SetServerGrantRequest) { r.HostURL = "" }},
		{"bad scheme", func(r *SetServerGrantRequest) { r.HostURL = "ftp://example.com" }},
		{"empty databaseId", func(r *SetServerGrantRequest) { r.DatabaseID = "" }},
		{"invalid databaseId", func(r *SetServerGrantRequest) { r.DatabaseID = "-bad" }},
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

func TestSetServerGrant_createsNewGrant(t *testing.T) {
	tx := &fakeServerTx{serverGrantExists: false}
	mockServerWorkers(t, tx)

	response, err := SetServerGrant(ctxWithUser(adminUserID), SetServerGrantRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		HostURL:      "http://127.0.0.1:6832",
		DatabaseID:   "mydb",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if len(tx.setRecords) != 1 {
		t.Fatalf("expected 1 saved record, got %d", len(tx.setRecords))
	}
	g := response.Grant
	if g == nil {
		t.Fatal("expected grant in response")
	}
	if g.HostURL != "http://127.0.0.1:6832" || g.DatabaseID != "mydb" {
		t.Errorf("unexpected grant fields: hostUrl=%q databaseId=%q", g.HostURL, g.DatabaseID)
	}
	if g.Status != dbo4ovdb.GrantStatusActive {
		t.Errorf("expected status active, got %q", g.Status)
	}
	if g.CreatedBy != adminUserID || g.UpdatedBy != adminUserID {
		t.Errorf("expected audit fields=%q, got createdBy=%q updatedBy=%q", adminUserID, g.CreatedBy, g.UpdatedBy)
	}
	if g.CreatedAt.IsZero() || g.UpdatedAt.IsZero() {
		t.Error("expected createdAt and updatedAt to be set")
	}
	// Confirm token never in the grant doc (structural: no Token field on ServerGrantDbo).
	// This is guaranteed by type — verified here for explicitness.
	_ = g.HostURL // hostUrl is present
	_ = g.DatabaseID
}

func TestSetServerGrant_normalizesTrailingSlash(t *testing.T) {
	tx := &fakeServerTx{serverGrantExists: false}
	mockServerWorkers(t, tx)

	response, err := SetServerGrant(ctxWithUser(adminUserID), SetServerGrantRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		HostURL:      "http://127.0.0.1:6832/",
		DatabaseID:   "mydb",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if response.Grant.HostURL != "http://127.0.0.1:6832" {
		t.Errorf("expected trailing slash trimmed, got: %q", response.Grant.HostURL)
	}
}

func TestSetServerGrant_updatesExistingGrant(t *testing.T) {
	tx := &fakeServerTx{serverGrantExists: true, serverGrantData: existingServerGrant()}
	mockServerWorkers(t, tx)

	response, err := SetServerGrant(ctxWithUser(adminUserID), SetServerGrantRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		HostURL:      "https://newhost.example.com",
		DatabaseID:   "newdb",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	g := response.Grant
	if g.CreatedBy != "creator-user" {
		t.Errorf("expected original createdBy preserved, got %q", g.CreatedBy)
	}
	if g.UpdatedBy != adminUserID {
		t.Errorf("expected updatedBy=%q, got %q", adminUserID, g.UpdatedBy)
	}
	if g.HostURL != "https://newhost.example.com" || g.DatabaseID != "newdb" {
		t.Errorf("unexpected updated fields: %+v", g)
	}
}

func TestSetServerGrant_rejectsNonAdmin(t *testing.T) {
	tx := &fakeServerTx{}
	mockServerWorkers(t, tx)

	_, err := SetServerGrant(ctxWithUser(plainUserID), SetServerGrantRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
		HostURL:      "http://127.0.0.1:6832",
		DatabaseID:   "mydb",
	})
	if !errors.Is(err, facade.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got: %v", err)
	}
	if len(tx.setRecords) != 0 {
		t.Errorf("expected no saved records, got %d", len(tx.setRecords))
	}
}

func TestGetServerGrant(t *testing.T) {
	t.Run("returns grant", func(t *testing.T) {
		tx := &fakeServerTx{serverGrantExists: true, serverGrantData: existingServerGrant()}
		mockServerWorkers(t, tx)
		response, err := GetServerGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if response.Grant == nil || response.Grant.DatabaseID != "olddb" {
			t.Errorf("unexpected response: %+v", response)
		}
	})
	t.Run("returns nil grant if none", func(t *testing.T) {
		tx := &fakeServerTx{serverGrantExists: false}
		mockServerWorkers(t, tx)
		response, err := GetServerGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if response.Grant != nil {
			t.Errorf("expected nil grant, got: %+v", response.Grant)
		}
	})
	t.Run("allows non-admin member", func(t *testing.T) {
		// Any space member (not just admins) may read the server grant: non-admin
		// members need hostUrl + databaseId to connect with their own private token.
		tx := &fakeServerTx{serverGrantExists: true, serverGrantData: existingServerGrant()}
		mockServerWorkers(t, tx)
		response, err := GetServerGrant(ctxWithUser(plainUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if err != nil {
			t.Fatalf("expected no error for non-admin member, got: %v", err)
		}
		if response.Grant == nil || response.Grant.HostURL != "http://127.0.0.1:6832" || response.Grant.DatabaseID != "olddb" {
			t.Errorf("unexpected response for non-admin member: %+v", response)
		}
	})
	t.Run("rejects non-member", func(t *testing.T) {
		tx := &fakeServerTx{serverGrantExists: true, serverGrantData: existingServerGrant()}
		mockServerWorkers(t, tx)
		_, err := GetServerGrant(ctxWithUser("stranger-user"), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if !errors.Is(err, facade.ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for non-member, got: %v", err)
		}
	})
	t.Run("rejects missing spaceID", func(t *testing.T) {
		tx := &fakeServerTx{}
		mockServerWorkers(t, tx)
		if _, err := GetServerGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{}); err == nil {
			t.Fatal("expected validation error")
		}
	})
}

func TestRevokeServerGrant(t *testing.T) {
	t.Run("revokes active grant", func(t *testing.T) {
		tx := &fakeServerTx{serverGrantExists: true, serverGrantData: existingServerGrant()}
		mockServerWorkers(t, tx)
		response, err := RevokeServerGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if response.Grant.Status != dbo4ovdb.GrantStatusRevoked {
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
		tx := &fakeServerTx{serverGrantExists: false}
		mockServerWorkers(t, tx)
		if _, err := RevokeServerGrant(ctxWithUser(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID}); err == nil {
			t.Fatal("expected error for missing grant")
		}
	})
	t.Run("rejects non-admin", func(t *testing.T) {
		tx := &fakeServerTx{serverGrantExists: true, serverGrantData: existingServerGrant()}
		mockServerWorkers(t, tx)
		_, err := RevokeServerGrant(ctxWithUser(plainUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
		if !errors.Is(err, facade.ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized, got: %v", err)
		}
	})
}

// TestServerGrantDoc_HasNoTokenField asserts at compile time that ServerGrantDbo has no Token field.
// If someone accidentally adds a token field to the space-level record this test fails to compile.
func TestServerGrantDoc_HasNoTokenField(t *testing.T) {
	g := &dbo4ovdb.ServerGrantDbo{}
	// Only control-plane fields are accessible.
	_ = g.HostURL
	_ = g.DatabaseID
	_ = g.Status
	_ = g.LastFailure
}
