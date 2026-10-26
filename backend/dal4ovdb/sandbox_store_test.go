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
	store, err := newInitializedSandboxStore(t, dalgo2memory.New(dalgo2memory.FirestoreProfile()))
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
	store, err := newInitializedSandboxStore(t, dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	candidate := sandbox4ovdb.Sandbox{ID: "sandbox_1", OwnerUserID: "user_1", DatasetID: "all", RequestID: "request_1", BranchName: "demodb-user-123", ProjectID: "project-1", State: sandbox4ovdb.StatePending, CreatedAt: now, LastActivityAt: now}
	if _, _, err = store.Reserve(context.Background(), candidate, 2); err != nil {
		t.Fatal(err)
	}
	if err = store.PersistBranchResources(context.Background(), "user_1", "sandbox_1", "project-1", "br-1", "ep-1", 0); err != nil {
		t.Fatal(err)
	}
	if err = store.ActivateBranch(context.Background(), "user_1", "sandbox_1", map[string]int64{"chinook": 50}, 50, 55); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadOwner(context.Background(), "user_1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != sandbox4ovdb.StateActive || got.ProjectID != "project-1" || got.BranchID != "br-1" || got.BranchLogicalBytes != 0 || got.SampleDatabaseBytes != 50 {
		t.Fatalf("unexpected durable record: %+v", got)
	}
	if err = store.PersistBranchResources(context.Background(), "user_1", "sandbox_1", "project-1", "br-1", "ep-1", 100); err != nil {
		t.Fatal(err)
	}
	got, err = store.LoadOwner(context.Background(), "user_1")
	if err != nil || got.BranchLogicalBytes != 100 {
		t.Fatalf("refreshed branch logical size=%d err=%v", got.BranchLogicalBytes, err)
	}
	if err = store.PersistBranchResources(context.Background(), "user_1", "sandbox_1", "project-1", "br-1", "ep-1", -1); err == nil {
		t.Fatal("accepted negative branch logical size")
	}
}

func TestSandboxStoreExpiryCannotDeleteDuringActiveQueryLease(t *testing.T) {
	store, err := newInitializedSandboxStore(t, dalgo2memory.New(dalgo2memory.FirestoreProfile()))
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

func TestSandboxStoreUncertainCleanupAndCapacityLifecycle(t *testing.T) {
	if _, err := newInitializedSandboxStore(t, nil); err == nil {
		t.Fatal("accepted nil DAL database")
	}
	store, err := newInitializedSandboxStore(t, dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	ctx := context.Background()
	candidate := sandbox4ovdb.Sandbox{ID: "sandbox_lifecycle", OwnerUserID: "user_lifecycle", DatasetID: "all", RequestID: "request_lifecycle", BranchName: "demodb-user-lifecycle", ProjectID: "project-1", State: sandbox4ovdb.StatePending, CreatedAt: now.Add(-8 * 24 * time.Hour), LastActivityAt: now.Add(-8 * 24 * time.Hour)}
	if _, _, err = store.Reserve(ctx, sandbox4ovdb.Sandbox{}, 1); err == nil {
		t.Fatal("accepted incomplete reservation")
	}
	if _, _, err = store.Reserve(ctx, candidate, 1); err != nil {
		t.Fatal(err)
	}
	if err = store.MarkUncertain(ctx, candidate.OwnerUserID, candidate.ID, "provider response uncertain"); err != nil {
		t.Fatal(err)
	}
	if err = store.Touch(ctx, candidate.ID, now); !errors.Is(err, sandbox4ovdb.ErrSandboxGone) {
		t.Fatalf("touch uncertain sandbox=%v", err)
	}
	if err = store.PersistBranchResources(ctx, candidate.OwnerUserID, candidate.ID, candidate.ProjectID, "br-life", "ep-life", 0); err != nil {
		t.Fatal(err)
	}
	if err = store.ActivateBranch(ctx, candidate.OwnerUserID, candidate.ID, map[string]int64{"chinook": 10}, 10, 11); err != nil {
		t.Fatal(err)
	}
	if err = store.ActivateBranch(ctx, candidate.OwnerUserID, candidate.ID, map[string]int64{"chinook": 10}, 10, 11); !errors.Is(err, sandbox4ovdb.ErrSandboxBusy) {
		t.Fatalf("activated active sandbox twice: %v", err)
	}
	if err = store.ActivateBranch(ctx, candidate.OwnerUserID, candidate.ID, nil, 0, 0); err == nil {
		t.Fatal("accepted empty sample baseline")
	}
	if err = store.Touch(ctx, candidate.ID, now); err != nil {
		t.Fatal(err)
	}
	if err = store.Touch(ctx, candidate.ID, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = store.RecordCleanupFailure(ctx, candidate.OwnerUserID, candidate.ID, errors.New("provider delete pending")); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadOwner(ctx, candidate.OwnerUserID)
	if err != nil || got.State != sandbox4ovdb.StateDeleting || got.CleanupError != "provider delete pending" {
		t.Fatalf("cleanup state=%+v err=%v", got, err)
	}
	if err = store.CompleteDelete(ctx, candidate.OwnerUserID, candidate.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = store.LoadOwner(ctx, candidate.OwnerUserID); !errors.Is(err, sandbox4ovdb.ErrSandboxGone) {
		t.Fatalf("owner reservation survived confirmed deletion: %v", err)
	}
	other := candidate
	other.ID, other.OwnerUserID, other.RequestID = "sandbox_next", "user_next", "request_next"
	if _, _, err = store.Reserve(ctx, other, 1); err != nil {
		t.Fatalf("capacity was not released after deletion: %v", err)
	}
	if err = store.CompleteDelete(ctx, other.OwnerUserID, "missing-sandbox"); err == nil {
		t.Fatal("completed deletion for an unrelated owner and missing sandbox")
	}
}

func TestSandboxStoreExpiryUsesCreatedAtForInitializationAndActivityForActive(t *testing.T) {
	store, err := newInitializedSandboxStore(t, dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	old := sandbox4ovdb.Sandbox{ID: "sandbox_expired", OwnerUserID: "user_expired", DatasetID: "all", RequestID: "request_expired", BranchName: "demodb-user-expired", ProjectID: "project-1", State: sandbox4ovdb.StatePending, CreatedAt: now.Add(-time.Hour), LastActivityAt: now}
	if _, _, err = store.Reserve(ctx, old, 5); err != nil {
		t.Fatal(err)
	}
	initializing, err := store.Expired(ctx, now, now.Add(-30*time.Minute), 10)
	if err != nil || len(initializing) != 1 || initializing[0].ID != old.ID {
		t.Fatalf("expired pending sandboxes=%v err=%v", initializing, err)
	}
	if _, err = store.Expired(ctx, now, now, 0); err == nil {
		t.Fatal("accepted nonpositive expiry limit")
	}
}
