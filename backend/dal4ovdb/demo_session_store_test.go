package dal4ovdb

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/demo4ovdb"
)

// readBeforeWriteDB is intentionally small and strict: Firestore transactions
// reject writes after an incomplete read phase, so this test makes that rule
// observable without needing credentials or an emulator.
type readBeforeWriteDB struct {
	dal.DB
	mu               sync.Mutex
	values           map[string]any
	reads            int
	wroteBeforeReads bool
	wrote            bool
}
type readBeforeWriteTx struct {
	dal.ReadwriteTransaction
	db *readBeforeWriteDB
}

func (db *readBeforeWriteDB) RunReadwriteTransaction(ctx context.Context, worker dal.RWTxWorker, _ ...dal.TransactionOption) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.reads = 0
	db.wroteBeforeReads = false
	db.wrote = false
	return worker(ctx, &readBeforeWriteTx{db: db})
}

func (db *readBeforeWriteDB) RunReadonlyTransaction(ctx context.Context, worker dal.ROTxWorker, _ ...dal.TransactionOption) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.wrote = false
	return worker(ctx, &readBeforeWriteTx{db: db})
}
func (db *readBeforeWriteDB) get(r record.Record) error {
	if db.wrote {
		return errors.New("Firestore read attempted after write")
	}
	db.reads++
	v, ok := db.values[r.Key().String()]
	if !ok {
		r.SetError(record.ErrRecordNotFound)
		return record.ErrRecordNotFound
	}
	switch target := r.Data().(type) {
	case *demoCapacity:
		*target = *(v.(*demoCapacity))
	case *demoOwnerRef:
		*target = *(v.(*demoOwnerRef))
	case *demoSessionRecord:
		*target = *(v.(*demoSessionRecord))
	default:
		t := target
		_ = t
	}
	r.SetError(nil)
	return nil
}
func (tx *readBeforeWriteTx) Get(_ context.Context, r record.Record) error { return tx.db.get(r) }
func (tx *readBeforeWriteTx) Set(_ context.Context, r record.Record) error {
	if tx.db.reads < 2 {
		tx.db.wroteBeforeReads = true
		return errors.New("write before required reads")
	}
	tx.db.wrote = true
	switch source := r.Data().(type) {
	case *demoCapacity:
		v := *source
		tx.db.values[r.Key().String()] = &v
	case *demoOwnerRef:
		v := *source
		tx.db.values[r.Key().String()] = &v
	case *demoSessionRecord:
		v := *source
		tx.db.values[r.Key().String()] = &v
	}
	return nil
}

func TestDemoSessionStoreReadsFirestoreStateBeforeReservationWrites(t *testing.T) {
	db := &readBeforeWriteDB{values: map[string]any{}}
	store, err := newInitializedDemoSessionStore(t, db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	_, err = store.Begin(context.Background(), demo4ovdb.Session{ID: "session-0000000001", OwnerUserID: "user_1", SpaceID: "space_1", RequestID: "request_1", OriginTokenHash: "hash", LocalPort: 6832, ExpiresAt: now.Add(time.Hour)}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if db.wroteBeforeReads {
		t.Fatal("reservation wrote before capacity and owner documents were read")
	}
}

func TestDemoSessionStoreNeverReadsAfterFirestoreWriteAcrossLifecycle(t *testing.T) {
	db := &readBeforeWriteDB{values: map[string]any{}}
	store, err := newInitializedDemoSessionStore(t, db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	first := demo4ovdb.Session{ID: "session-0000000001", OwnerUserID: "user_1", SpaceID: "space_1", RequestID: "request_1", OriginTokenHash: "hash-1", ProxyURL: "https://cloud.openvaultdb.com/users/user_1/demo-sneat-space/ovdb", LocalPort: 6832, ExpiresAt: now.Add(time.Hour)}
	begin, err := store.Begin(ctx, first, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.PersistResources(ctx, "user_1", begin.Session.ID, demo4ovdb.Resources{RouteID: "route-1", TunnelID: "tunnel-1", DNSID: "dns-1"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.Activate(ctx, "user_1", begin.Session.ID); err != nil {
		t.Fatal(err)
	}
	active, err := store.Active(ctx, "user_1", "space_1", now)
	if err != nil || active.ProxyURL != first.ProxyURL {
		t.Fatalf("active proxy URL=%q err=%v", active.ProxyURL, err)
	}
	second := demo4ovdb.Session{ID: "session-0000000002", OwnerUserID: "user_1", SpaceID: "space_1", RequestID: "request_2", OriginTokenHash: "hash-2", LocalPort: 6833, ExpiresAt: now.Add(time.Hour + demo4ovdb.OwnerAdmissionInterval)}
	begin, err = store.Begin(ctx, second, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.PersistResources(ctx, "user_1", begin.Session.ID, demo4ovdb.Resources{RouteID: "route-2", TunnelID: "tunnel-2", DNSID: "dns-2"}); err != nil {
		t.Fatal(err)
	}
	_, previous, err := store.Activate(ctx, "user_1", begin.Session.ID)
	if err != nil || previous == nil {
		t.Fatalf("activate replacement previous=%+v err=%v", previous, err)
	}
	if err = store.CompleteReplacementCleanup(ctx, "user_1", begin.Session.ID, previous.ID); err != nil {
		t.Fatal(err)
	}
	ended, err := store.BeginEnd(ctx, "user_1", begin.Session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CompleteCleanup(ctx, "user_1", ended.ID); err != nil {
		t.Fatal(err)
	}
}

func TestExpiredQuerySkipsMoreThanOneHundredCleanedSessionsBeforeLimit(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	store, err := newInitializedDemoSessionStore(t, db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 101; i++ {
		stored := &demoSessionRecord{ID: fmt.Sprintf("cleaned-%03d", i), OwnerUserID: "user", SpaceID: "space", RequestID: "request", OriginTokenHash: "hash", ExpiresAt: now.Add(-time.Minute), State: string(demo4ovdb.SessionCleaned)}
		if err = db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return tx.Set(ctx, record.NewRecordWithData(globalKey(demoSessionsCollection, stored.ID), stored))
		}); err != nil {
			t.Fatal(err)
		}
	}
	expired := &demoSessionRecord{ID: "expired-live", OwnerUserID: "user", SpaceID: "space", RequestID: "request", OriginTokenHash: "hash", ExpiresAt: now.Add(-time.Minute), State: string(demo4ovdb.SessionActive)}
	if err = db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, record.NewRecordWithData(globalKey(demoSessionsCollection, expired.ID), expired))
	}); err != nil {
		t.Fatal(err)
	}
	items, err := store.Expired(ctx, now, 1)
	if err != nil || len(items) != 1 || items[0].ID != "expired-live" {
		t.Fatalf("expired=%+v err=%v", items, err)
	}
}

func TestDemoSessionStoreRecoversUncertainReservationOnlyAfterDurableReconcile(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	store, err := newInitializedDemoSessionStore(t, db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	reserved, err := store.Begin(ctx, demo4ovdb.Session{
		ID: "session-0000000003", OwnerUserID: "user_3", SpaceID: "space_3", RequestID: "request_3",
		OriginTokenHash: "hash-3", ProxyURL: "https://cloud.openvaultdb.com/users/user_3/demo-sneat-space/ovdb",
		LocalPort: 6832, ExpiresAt: now.Add(-time.Minute),
	}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.LoadPending(ctx, "user_3", reserved.Session.ID); err != nil {
		t.Fatal(err)
	}
	if err = store.MarkProvisionUncertain(ctx, "user_3", reserved.Session.ID, errors.New("persist callback timed out")); err != nil {
		t.Fatal(err)
	}
	if _, err = store.BeginExpiredCleanup(ctx, reserved.Session.ID, now); !errors.Is(err, demo4ovdb.ErrBusy) {
		t.Fatalf("uncertain reservation cleanup=%v, want busy", err)
	}
	resources := demo4ovdb.Resources{RouteID: "route-3", TunnelID: "tunnel-3", DNSID: "dns-3"}
	if err = store.ResolveUncertain(ctx, "user_3", reserved.Session.ID, resources); err != nil {
		t.Fatal(err)
	}
	cleanup, err := store.BeginExpiredCleanup(ctx, reserved.Session.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if cleanup.Resources != resources {
		t.Fatalf("reconciled resources=%+v", cleanup.Resources)
	}
	if err = store.RecordCleanupFailure(ctx, "user_3", reserved.Session.ID, errors.New("temporary deletion failure")); err != nil {
		t.Fatal(err)
	}
	if err = store.CompleteCleanup(ctx, "user_3", reserved.Session.ID); err != nil {
		t.Fatal(err)
	}
}

func TestDemoSessionStoreAdmissionReplayExpiryAndCapacityBranches(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	store, err := newInitializedDemoSessionStore(t, db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	first := demo4ovdb.Session{ID: "session-0000000010", OwnerUserID: "user_10", SpaceID: "space_10", RequestID: "request_10", OriginTokenHash: "hash-10", LocalPort: 6832, ExpiresAt: now.Add(time.Hour)}
	reserved, err := store.Begin(ctx, first, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.PersistResources(ctx, first.OwnerUserID, first.ID, demo4ovdb.Resources{TunnelID: "tunnel"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.Activate(ctx, first.OwnerUserID, first.ID); err != nil {
		t.Fatal(err)
	}
	if replay, err := store.Begin(ctx, demo4ovdb.Session{ID: "session-0000000011", OwnerUserID: first.OwnerUserID, SpaceID: first.SpaceID, RequestID: first.RequestID, OriginTokenHash: first.OriginTokenHash, LocalPort: first.LocalPort, ExpiresAt: first.ExpiresAt}, 1); err != nil || !replay.Replay || replay.Session.ID != reserved.Session.ID {
		t.Fatalf("same request replay=%+v err=%v", replay, err)
	}
	if _, err = store.Begin(ctx, demo4ovdb.Session{ID: "session-0000000012", OwnerUserID: first.OwnerUserID, SpaceID: first.SpaceID, RequestID: "different", OriginTokenHash: "hash-12", LocalPort: 6833, ExpiresAt: first.ExpiresAt}, 1); !errors.Is(err, demo4ovdb.ErrRateLimited) {
		t.Fatalf("rapid owner admission=%v", err)
	}
	if _, err = store.Begin(ctx, demo4ovdb.Session{ID: "session-0000000013", OwnerUserID: "user_13", SpaceID: "space_13", RequestID: "request", OriginTokenHash: "hash", LocalPort: 6833, ExpiresAt: first.ExpiresAt}, 1); !errors.Is(err, demo4ovdb.ErrCapacity) {
		t.Fatalf("capacity admission=%v", err)
	}
	// The immutable deadline used by Begin is later than the old expiry, so an
	// expired same request is not replayed and receives a new reservation.
	newDeadline := now.Add(2*time.Hour + demo4ovdb.OwnerAdmissionInterval)
	next, err := store.Begin(ctx, demo4ovdb.Session{ID: "session-0000000014", OwnerUserID: first.OwnerUserID, SpaceID: first.SpaceID, RequestID: first.RequestID, OriginTokenHash: first.OriginTokenHash, LocalPort: first.LocalPort, ExpiresAt: newDeadline}, 2)
	if err != nil || next.Replay || next.Session.ID != "session-0000000014" || next.Session.PreviousSessionID != first.ID {
		t.Fatalf("expired replay result=%+v err=%v", next, err)
	}
}
