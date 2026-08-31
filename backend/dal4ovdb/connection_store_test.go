package dal4ovdb

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
)

type connectionStoreFakeDB struct {
	dal.DB
	mu     sync.Mutex
	values map[string]any
}

func (f *connectionStoreFakeDB) Get(_ context.Context, r record.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.get(r)
}

func (f *connectionStoreFakeDB) RunReadwriteTransaction(ctx context.Context, worker dal.RWTxWorker, _ ...dal.TransactionOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return worker(ctx, &connectionStoreFakeTx{db: f})
}

func (f *connectionStoreFakeDB) get(r record.Record) error {
	value, ok := f.values[r.Key().String()]
	if !ok {
		r.SetError(record.ErrRecordNotFound)
		return record.ErrRecordNotFound
	}
	switch target := r.Data().(type) {
	case *connection4ovdb.Connection:
		stored := value.(*connection4ovdb.Connection)
		*target = *cloneConnection(stored)
	case *spaceConnectionRef:
		stored := value.(*spaceConnectionRef)
		*target = *stored
	default:
		return fmt.Errorf("unsupported fake read type %T", target)
	}
	r.SetError(nil)
	return nil
}

func (f *connectionStoreFakeDB) set(r record.Record) error {
	switch source := r.Data().(type) {
	case *connection4ovdb.Connection:
		f.values[r.Key().String()] = cloneConnection(source)
	case *spaceConnectionRef:
		copy := *source
		f.values[r.Key().String()] = &copy
	default:
		return fmt.Errorf("unsupported fake write type %T", source)
	}
	return nil
}

type connectionStoreFakeTx struct {
	dal.ReadwriteTransaction
	db *connectionStoreFakeDB
}

func (t *connectionStoreFakeTx) Get(_ context.Context, r record.Record) error {
	return t.db.get(r)
}

func (t *connectionStoreFakeTx) Set(_ context.Context, r record.Record) error {
	return t.db.set(r)
}

func TestConnectionStoreEnsureConnectionAtomicallyMergesSpaces(t *testing.T) {
	t.Parallel()
	db := &connectionStoreFakeDB{values: make(map[string]any)}
	store, err := NewConnectionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	candidate := func(spaceID string) *connection4ovdb.Connection {
		return &connection4ovdb.Connection{
			ID: "github-99-app", ApplicationID: "sneat.app", CreatedByUserID: "user-1",
			InstallationID: 42, RepositoryID: 99, Owner: "octo", Name: "vault", Branch: "main",
			SpaceIDs: []string{spaceID}, Onboarding: connection4ovdb.Onboarding{
				State: connection4ovdb.OnboardingPending, PRBranch: "openvaultdb/onboard-github-99-app", StartedAt: now,
			},
			CreatedAt: now, UpdatedAt: now,
		}
	}
	spaces := []string{"space-1", "space-2"}
	created := make(chan bool, len(spaces))
	errors := make(chan error, len(spaces))
	var workers sync.WaitGroup
	for _, spaceID := range spaces {
		spaceID := spaceID
		workers.Add(1)
		go func() {
			defer workers.Done()
			_, wasCreated, ensureErr := store.EnsureConnection(context.Background(), candidate(spaceID))
			created <- wasCreated
			errors <- ensureErr
		}()
	}
	workers.Wait()
	close(created)
	close(errors)
	createdCount := 0
	for wasCreated := range created {
		if wasCreated {
			createdCount++
		}
	}
	for ensureErr := range errors {
		if ensureErr != nil {
			t.Fatal(ensureErr)
		}
	}
	if createdCount != 1 {
		t.Fatalf("created count = %d, want exactly one connection", createdCount)
	}
	connection, err := store.GetConnection(context.Background(), "github-99-app")
	if err != nil {
		t.Fatal(err)
	}
	if len(connection.SpaceIDs) != 2 || !containsString(connection.SpaceIDs, "space-1") || !containsString(connection.SpaceIDs, "space-2") {
		t.Fatalf("concurrent Space attachments were lost: %+v", connection.SpaceIDs)
	}
	for _, spaceID := range spaces {
		bySpace, getErr := store.GetConnectionForSpace(context.Background(), "sneat.app", spaceID)
		if getErr != nil || bySpace.ID != connection.ID {
			t.Fatalf("Space %q mapping = %+v, err=%v", spaceID, bySpace, getErr)
		}
	}
}
