package dal4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
)

func TestSandboxStoreEnforcesOneGlobalSandboxPerOwnerAndReplaysIdempotently(t *testing.T) {
	store, err := NewSandboxStore(dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	candidate := sandbox4ovdb.Sandbox{ID: "sandbox_1", OwnerUserID: "user_1", DatasetID: "all", RequestID: "request_1", BranchName: "demodb-user-123", ProjectID: "project-1", State: sandbox4ovdb.StatePending, CreatedAt: now, LastActivityAt: now}
	created, replay, err := store.Reserve(context.Background(), candidate, 1)
	if err != nil || replay || created.ID != candidate.ID {
		t.Fatalf("reserve = %+v, replay=%v, err=%v", created, replay, err)
	}
	_, replay, err = store.Reserve(context.Background(), candidate, 1)
	if err != nil || !replay {
		t.Fatalf("same request should replay: replay=%v err=%v", replay, err)
	}
	other := candidate
	other.ID, other.RequestID = "sandbox_2", "request_2"
	if _, _, err = store.Reserve(context.Background(), other, 1); !errors.Is(err, sandbox4ovdb.ErrSandboxExists) {
		t.Fatalf("second dataset clone for one owner should be rejected, got %v", err)
	}
}

func TestSandboxStoreNeverPersistsConnectionCredentials(t *testing.T) {
	// The storage model has no endpoint, role, DSN, or password fields. Verify
	// normal provisioning state round-trips only its public provider IDs.
	store, err := NewSandboxStore(dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	candidate := sandbox4ovdb.Sandbox{ID: "sandbox_1", OwnerUserID: "user_1", DatasetID: "all", RequestID: "request_1", BranchName: "demodb-user-123", ProjectID: "project-1", State: sandbox4ovdb.StatePending, CreatedAt: now, LastActivityAt: now}
	if _, _, err = store.Reserve(context.Background(), candidate, 2); err != nil {
		t.Fatal(err)
	}
	if err = store.PersistBranchResources(context.Background(), "user_1", "sandbox_1", "project-1", "br-1", "ep-1", 100); err != nil {
		t.Fatal(err)
	}
	if err = store.ActivateBranch(context.Background(), "user_1", "sandbox_1", map[string]int64{"chinook": 50}, 50, 55); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadOwner(context.Background(), "user_1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != sandbox4ovdb.StateActive || got.ProjectID != "project-1" || got.BranchID != "br-1" || got.BranchLogicalBytes != 100 || got.SampleDatabaseBytes != 50 {
		t.Fatalf("unexpected durable record: %+v", got)
	}
}

func TestSandboxStoreExpiryCannotDeleteDuringActiveQueryLease(t *testing.T) {
	store, err := NewSandboxStore(dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	candidate := sandbox4ovdb.Sandbox{ID: "sandbox_lease", OwnerUserID: "user_lease", DatasetID: "all", RequestID: "request_lease", BranchName: "demodb-user-lease", ProjectID: "project-1", State: sandbox4ovdb.StatePending, CreatedAt: now, LastActivityAt: now}
	if _, _, err = store.Reserve(context.Background(), candidate, 10); err != nil {
		t.Fatal(err)
	}
	if err = store.PersistBranchResources(context.Background(), candidate.OwnerUserID, candidate.ID, candidate.ProjectID, "br-lease", "ep-lease", 100); err != nil {
		t.Fatal(err)
	}
	if err = store.ActivateBranch(context.Background(), candidate.OwnerUserID, candidate.ID, map[string]int64{"chinook": 50}, 50, 55); err != nil {
		t.Fatal(err)
	}
	if err = store.BeginQuery(context.Background(), candidate.OwnerUserID, candidate.ID, "lease-1", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err = store.BeginDelete(context.Background(), candidate.OwnerUserID, candidate.ID); !errors.Is(err, sandbox4ovdb.ErrSandboxBusy) {
		t.Fatalf("delete during query=%v", err)
	}
	if err = store.EndQuery(context.Background(), candidate.OwnerUserID, candidate.ID, "lease-1"); err != nil {
		t.Fatal(err)
	}
	if _, err = store.BeginDelete(context.Background(), candidate.OwnerUserID, candidate.ID); err != nil {
		t.Fatalf("delete after query=%v", err)
	}
}
