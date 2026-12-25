package dal4ovdb

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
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
	case *connection4ovdb.Session:
		stored := value.(*connection4ovdb.Session)
		*target = *stored
		target.NonceHash = append([]byte(nil), stored.NonceHash...)
	case *export4ovdb.Receipt:
		stored := value.(*export4ovdb.Receipt)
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
	case *connection4ovdb.Session:
		copy := *source
		copy.NonceHash = append([]byte(nil), source.NonceHash...)
		f.values[r.Key().String()] = &copy
	case *export4ovdb.Receipt:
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
	if len(connection.SpaceIDs) != 2 || !slices.Contains(connection.SpaceIDs, "space-1") || !slices.Contains(connection.SpaceIDs, "space-2") {
		t.Fatalf("concurrent Space attachments were lost: %+v", connection.SpaceIDs)
	}
	for _, spaceID := range spaces {
		bySpace, getErr := store.GetConnectionForSpace(context.Background(), "sneat.app", spaceID)
		if getErr != nil || bySpace.ID != connection.ID {
			t.Fatalf("Space %q mapping = %+v, err=%v", spaceID, bySpace, getErr)
		}
	}
}

func TestConnectionStoreEnsureConnectionValidationAndConflicts(t *testing.T) {
	t.Parallel()
	db := &connectionStoreFakeDB{values: make(map[string]any)}
	store, err := NewConnectionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.EnsureConnection(context.Background(), nil); err == nil {
		t.Fatal("expected nil connection to fail")
	}
	if _, _, err = store.EnsureConnection(context.Background(), &connection4ovdb.Connection{}); err == nil {
		t.Fatal("expected invalid connection to fail")
	}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	candidate := &connection4ovdb.Connection{
		ID: "github-99-app", ApplicationID: "sneat.app", CreatedByUserID: "user-1",
		InstallationID: 42, RepositoryID: 99, Owner: "octo", Name: "vault", Branch: "main",
		SpaceIDs: []string{"space-1"}, Onboarding: connection4ovdb.Onboarding{
			State: connection4ovdb.OnboardingPending, PRBranch: "openvaultdb/onboard-github-99-app", StartedAt: now,
		}, CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err = store.EnsureConnection(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	identityConflict := *candidate
	identityConflict.RepositoryID = 100
	if _, _, err = store.EnsureConnection(context.Background(), &identityConflict); err == nil {
		t.Fatal("expected stable repository identity conflict")
	}
	spaceConflict := *candidate
	spaceConflict.ID = "github-100-app"
	spaceConflict.RepositoryID = 100
	if _, _, err = store.EnsureConnection(context.Background(), &spaceConflict); err == nil {
		t.Fatal("expected Space repository conflict")
	}
	if _, err = store.GetConnection(context.Background(), "missing"); !errors.Is(err, connection4ovdb.ErrConnectionNotFound) {
		t.Fatalf("expected missing connection, got %v", err)
	}
	if cloneConnection(nil) != nil {
		t.Fatal("nil connection clone must remain nil")
	}
}

func TestNewConnectionStoreRejectsNilDatabase(t *testing.T) {
	if _, err := NewConnectionStore(nil); err == nil {
		t.Fatal("expected nil database to fail")
	}
}

func TestConnectionStoreUpdateConnection(t *testing.T) {
	t.Parallel()
	db := &connectionStoreFakeDB{values: make(map[string]any)}
	store, err := NewConnectionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.UpdateConnection(context.Background(), "", func(*connection4ovdb.Connection) error { return nil }); err == nil {
		t.Fatal("expected empty id to fail")
	}
	if _, err = store.UpdateConnection(context.Background(), "connection", nil); err == nil {
		t.Fatal("expected nil update function to fail")
	}
	if _, err = store.UpdateConnection(context.Background(), "missing", func(*connection4ovdb.Connection) error { return nil }); !errors.Is(err, connection4ovdb.ErrConnectionNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	candidate := &connection4ovdb.Connection{
		ID: "github-99-app", ApplicationID: "sneat.app", CreatedByUserID: "user-1",
		InstallationID: 42, RepositoryID: 99, Owner: "octo", Name: "vault", Branch: "main",
		SpaceIDs: []string{"space-1"}, Onboarding: connection4ovdb.Onboarding{
			State: connection4ovdb.OnboardingPending, PRBranch: "openvaultdb/onboard-github-99-app", StartedAt: now,
		},
		CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err = store.EnsureConnection(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("reject update")
	if _, err = store.UpdateConnection(context.Background(), candidate.ID, func(*connection4ovdb.Connection) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("expected update error, got %v", err)
	}
	updatedAt := now.Add(time.Minute)
	updated, err := store.UpdateConnection(context.Background(), candidate.ID, func(connection *connection4ovdb.Connection) error {
		connection.Onboarding.State = connection4ovdb.OnboardingPROpen
		connection.Onboarding.PRNumber = 7
		connection.Onboarding.PRHeadSHA = "head-sha"
		connection.UpdatedAt = updatedAt
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Onboarding.State != connection4ovdb.OnboardingPROpen || updated.Onboarding.PRNumber != 7 || !updated.UpdatedAt.Equal(updatedAt) {
		t.Fatalf("unexpected update: %+v", updated)
	}
	updated.SpaceIDs[0] = "mutated"
	stored, err := store.GetConnection(context.Background(), candidate.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.SpaceIDs[0] != "space-1" {
		t.Fatal("returned connection must not alias stored Space ids")
	}
}

func TestConnectionStoreSessionLifecycle(t *testing.T) {
	t.Parallel()
	db := &connectionStoreFakeDB{values: make(map[string]any)}
	store, err := NewConnectionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CreateSession(context.Background(), nil); err == nil {
		t.Fatal("expected nil session to fail")
	}
	if err = store.CreateSession(context.Background(), &connection4ovdb.Session{}); err == nil {
		t.Fatal("expected invalid session to fail")
	}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	digest := sha256.Sum256([]byte("nonce"))
	session := &connection4ovdb.Session{
		ID: "session-1", ApplicationID: "sneat.app", UserID: "user-1", SpaceID: "space-1",
		Operation: connection4ovdb.ConnectOperation, NonceHash: digest[:], CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute),
	}
	if err = store.CreateSession(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	if err = store.CreateSession(context.Background(), session); err == nil {
		t.Fatal("expected duplicate session to fail")
	}
	wrongDigest := sha256.Sum256([]byte("wrong"))
	if _, err = store.ConsumeSession(context.Background(), session.ID, wrongDigest[:], session.ApplicationID, session.UserID, now); !errors.Is(err, connection4ovdb.ErrSessionNonce) {
		t.Fatalf("expected nonce mismatch, got %v", err)
	}
	if _, err = store.ConsumeSession(context.Background(), session.ID, digest[:], session.ApplicationID, "other-user", now); !errors.Is(err, connection4ovdb.ErrSessionIdentity) {
		t.Fatalf("expected identity mismatch, got %v", err)
	}
	consumed, err := store.ConsumeSession(context.Background(), session.ID, digest[:], session.ApplicationID, session.UserID, now)
	if err != nil {
		t.Fatal(err)
	}
	if consumed.ConsumedAt == nil || !consumed.ConsumedAt.Equal(now) {
		t.Fatalf("session was not consumed atomically: %+v", consumed)
	}
	consumed.NonceHash[0] ^= 0xff
	if _, err = store.ConsumeSession(context.Background(), session.ID, digest[:], session.ApplicationID, session.UserID, now); !errors.Is(err, connection4ovdb.ErrSessionConsumed) {
		t.Fatalf("expected replay rejection, got %v", err)
	}
	if _, err = store.ConsumeSession(context.Background(), "missing", digest[:], session.ApplicationID, session.UserID, now); !errors.Is(err, connection4ovdb.ErrSessionNotFound) {
		t.Fatalf("expected missing session, got %v", err)
	}
	expired := *session
	expired.ID = "session-expired"
	expired.NonceHash = append([]byte(nil), digest[:]...)
	expired.ExpiresAt = now.Add(time.Minute)
	if err = store.CreateSession(context.Background(), &expired); err != nil {
		t.Fatal(err)
	}
	if _, err = store.ConsumeSession(context.Background(), expired.ID, digest[:], expired.ApplicationID, expired.UserID, expired.ExpiresAt); !errors.Is(err, connection4ovdb.ErrSessionExpired) {
		t.Fatalf("expected expired session, got %v", err)
	}
}

func TestConnectionStoreGetConnectionForSpaceValidation(t *testing.T) {
	t.Parallel()
	store, err := NewConnectionStore(&connectionStoreFakeDB{values: make(map[string]any)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.GetConnectionForSpace(context.Background(), "", "space-1"); err == nil {
		t.Fatal("expected empty application id to fail")
	}
	if _, err = store.GetConnectionForSpace(context.Background(), "sneat.app", ""); err == nil {
		t.Fatal("expected empty Space id to fail")
	}
	if _, err = store.GetConnectionForSpace(context.Background(), "sneat.app", "space-1"); !errors.Is(err, connection4ovdb.ErrConnectionNotFound) {
		t.Fatalf("expected missing reference, got %v", err)
	}
}
