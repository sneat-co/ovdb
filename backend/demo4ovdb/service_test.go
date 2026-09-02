package demo4ovdb

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type memoryStore struct {
	mu            sync.Mutex
	sessions      map[string]Session
	active        map[string]string
	op            map[string]string
	lastAdmission map[string]time.Time
	capacity      int
}

func newMemoryStore() *memoryStore {
	return &memoryStore{sessions: map[string]Session{}, active: map[string]string{}, op: map[string]string{}, lastAdmission: map[string]time.Time{}}
}
func (s *memoryStore) Begin(_ context.Context, candidate Session, limit int) (BeginResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id := s.active[candidate.OwnerUserID]; id != "" {
		old := s.sessions[id]
		if old.RequestID == candidate.RequestID && old.LocalPort == candidate.LocalPort && old.OriginTokenHash == candidate.OriginTokenHash && old.State == SessionActive && old.ExpiresAt.After(candidate.ExpiresAt.Add(-MaxLifetime)) {
			return BeginResult{Session: old, Replay: true}, nil
		}
	}
	if s.op[candidate.OwnerUserID] != "" {
		return BeginResult{}, ErrBusy
	}
	now := candidate.ExpiresAt.Add(-MaxLifetime)
	if last := s.lastAdmission[candidate.OwnerUserID]; !last.IsZero() && now.Before(last.Add(OwnerAdmissionInterval)) {
		return BeginResult{}, ErrRateLimited
	}
	if s.capacity >= limit {
		return BeginResult{}, ErrCapacity
	}
	if prior := s.active[candidate.OwnerUserID]; prior != "" {
		candidate.PreviousSessionID = prior
	}
	candidate.State = SessionPending
	candidate.UncertainResources = true
	s.sessions[candidate.ID] = candidate
	s.op[candidate.OwnerUserID] = candidate.ID
	s.lastAdmission[candidate.OwnerUserID] = now
	s.capacity++
	return BeginResult{Session: candidate}, nil
}
func (s *memoryStore) PersistResources(_ context.Context, owner, id string, r Resources) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.op[owner] != id {
		return ErrBusy
	}
	v := s.sessions[id]
	v.Resources = r
	s.sessions[id] = v
	return nil
}
func (s *memoryStore) LoadPending(_ context.Context, owner, id string) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.op[owner] != id {
		return Session{}, ErrBusy
	}
	v, ok := s.sessions[id]
	if !ok || v.State != SessionPending {
		return Session{}, ErrNotFound
	}
	return v, nil
}
func (s *memoryStore) Activate(_ context.Context, owner, id string) (Session, *Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.op[owner] != id {
		return Session{}, nil, ErrBusy
	}
	v := s.sessions[id]
	if v.State != SessionPending {
		return Session{}, nil, ErrBusy
	}
	var previous *Session
	if v.PreviousSessionID != "" {
		p := s.sessions[v.PreviousSessionID]
		p.State = SessionCleanupPending
		s.sessions[p.ID] = p
		previous = &p
	} else {
		delete(s.op, owner)
	}
	v.State = SessionActive
	s.sessions[id] = v
	s.active[owner] = id
	return v, previous, nil
}
func (s *memoryStore) Active(_ context.Context, owner, space string, now time.Time) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sessions[s.active[owner]]
	if !ok || v.SpaceID != space || v.State != SessionActive || !now.Before(v.ExpiresAt) {
		return nil, ErrNotFound
	}
	return &v, nil
}
func (s *memoryStore) BeginEnd(_ context.Context, owner, id string) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sessions[id]
	if !ok || v.OwnerUserID != owner || s.active[owner] != id || s.op[owner] != "" {
		return Session{}, ErrNotFound
	}
	v.State = SessionCleanupPending
	s.sessions[id] = v
	s.op[owner] = id
	return v, nil
}
func (s *memoryStore) BeginExpiredCleanup(_ context.Context, id string, now time.Time) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sessions[id]
	if !ok || now.Before(v.ExpiresAt) || v.State == SessionCleaned || v.UncertainResources {
		return Session{}, ErrNotFound
	}
	if s.op[v.OwnerUserID] != "" && s.op[v.OwnerUserID] != id {
		return Session{}, ErrBusy
	}
	v.State = SessionCleanupPending
	s.sessions[id] = v
	s.op[v.OwnerUserID] = id
	return v, nil
}
func (s *memoryStore) CompleteCleanup(_ context.Context, owner, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.sessions[id]
	if s.op[owner] != id || v.UncertainResources || (v.State != SessionCleanupPending && v.State != SessionPending) {
		return ErrBusy
	}
	v.State = SessionCleaned
	s.sessions[id] = v
	if s.active[owner] == id {
		delete(s.active, owner)
	}
	delete(s.op, owner)
	s.capacity--
	return nil
}
func (s *memoryStore) CompleteReplacementCleanup(_ context.Context, owner, operation, previous string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.op[owner] != operation {
		return ErrBusy
	}
	v := s.sessions[previous]
	if v.State != SessionCleanupPending {
		return ErrBusy
	}
	v.State = SessionCleaned
	s.sessions[previous] = v
	delete(s.op, owner)
	s.capacity--
	return nil
}
func (s *memoryStore) MarkProvisionUncertain(_ context.Context, owner, id string, cause error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.op[owner] != id {
		return ErrBusy
	}
	v := s.sessions[id]
	v.UncertainResources, v.CleanupError = true, cause.Error()
	s.sessions[id] = v
	return nil
}
func (s *memoryStore) ResolveUncertain(_ context.Context, owner, id string, resources Resources) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.op[owner] != id {
		return ErrBusy
	}
	v := s.sessions[id]
	if !v.UncertainResources {
		return ErrBusy
	}
	v.UncertainResources = false
	v.Resources = resources
	s.sessions[id] = v
	return nil
}
func (s *memoryStore) RecordCleanupFailure(_ context.Context, owner, id string, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.op[owner] != id {
		return ErrBusy
	}
	v := s.sessions[id]
	v.CleanupError = err.Error()
	s.sessions[id] = v
	return nil
}
func (s *memoryStore) Expired(_ context.Context, now time.Time, _ int) (out []Session, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.sessions {
		if !now.Before(v.ExpiresAt) && v.State != SessionCleaned {
			out = append(out, v)
		}
	}
	return out, nil
}

type fakeSpaces struct {
	calls int
	err   error
}

func (f *fakeSpaces) EnsureDemoSpace(context.Context, string, string) (string, error) {
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	return "space_1", nil
}

type fakeIDs struct {
	n   int
	err error
}

func (f *fakeIDs) NewSessionID() (string, error) {
	f.n++
	if f.err != nil {
		return "", f.err
	}
	return "session-000000000" + string(rune('0'+f.n)), nil
}

type fakeTunnel struct {
	calls, tokenCalls  int
	ports              []int
	origins            []string
	failDelete         bool
	failProvision      bool
	lostProvisionReply bool
	uncertainProvision bool
	reconcileErr       error
	deleted            []Resources
	cancelAfterDelete  func()
}

func (f *fakeTunnel) Provision(_ context.Context, s Session, origin string, persist func(Resources) error) (string, string, error) {
	f.calls++
	f.ports = append(f.ports, s.LocalPort)
	f.origins = append(f.origins, origin)
	if f.lostProvisionReply {
		// Model a successful provider-side create whose response was lost before
		// its ID could reach the persistence callback.
		return "", "", errors.New("Cloudflare create response lost")
	}
	r := Resources{RouteID: "route", TunnelID: "tunnel", DNSID: "dns"}
	if err := persist(r); err != nil {
		return "", "", err
	}
	if f.failProvision {
		return "", "", errors.New("provision failed")
	}
	if f.uncertainProvision {
		return "", "", ErrUncertainCloudflareResources
	}
	return "https://ovdb-demo-" + s.ID + ".openvaultdb.com/", "connector", nil
}
func (f *fakeTunnel) Token(context.Context, Session) (string, error) {
	f.tokenCalls++
	return "connector-replay", nil
}
func (f *fakeTunnel) Reconcile(_ context.Context, _ Session) (Resources, error) {
	if f.reconcileErr != nil {
		return Resources{}, f.reconcileErr
	}
	return Resources{RouteID: "route", TunnelID: "tunnel", DNSID: "dns"}, nil
}
func (f *fakeTunnel) Delete(_ context.Context, session Session) error {
	// Test callers inspect the resource passed to this cleanup boundary.
	// It must have been reloaded from durable state, not copied before callbacks.
	f.deleted = append(f.deleted, session.Resources)
	if f.cancelAfterDelete != nil {
		cancel := f.cancelAfterDelete
		f.cancelAfterDelete = nil
		cancel()
	}
	if f.failDelete {
		return errors.New("delete failed")
	}
	return nil
}

type fakeEdge struct {
	put       EdgeSession
	deletes   []string
	errPut    error
	errDelete error
}

func (f *fakeEdge) Put(_ context.Context, _ string, v EdgeSession) error {
	f.put = v
	return f.errPut
}
func (f *fakeEdge) Delete(_ context.Context, id string) error {
	f.deletes = append(f.deletes, id)
	return f.errDelete
}

func newService(t *testing.T, now *time.Time, tunnels *fakeTunnel) (*Service, *memoryStore) {
	t.Helper()
	store := newMemoryStore()
	s, err := NewService(Config{Store: store, Spaces: &fakeSpaces{}, Tunnels: tunnels, Edge: &fakeEdge{}, IDs: &fakeIDs{}, Now: func() time.Time { return *now }, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return s, store
}
func TestServiceSameRequestReplaysExactPortAndOrigin(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	tunnels := new(fakeTunnel)
	s, _ := newService(t, &now, tunnels)
	first, err := s.Create(context.Background(), "user_1", "request_1", 6832, "caller-origin")
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.Create(context.Background(), "user_1", "request_1", 6832, "caller-origin")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != again.ID || !first.ExpiresAt.Equal(again.ExpiresAt) || tunnels.calls != 1 || tunnels.tokenCalls != 1 || tunnels.ports[0] != 6832 || tunnels.origins[0] != "caller-origin" {
		t.Fatalf("first=%+v replay=%+v tunnels=%+v", first, again, tunnels)
	}
}
func TestServiceDifferentConcurrentOwnerRequestIsBusy(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	tunnels := new(fakeTunnel)
	s, store := newService(t, &now, tunnels)
	_, err := store.Begin(context.Background(), Session{ID: "pending-000000000", OwnerUserID: "user_1", SpaceID: "space_1", RequestID: "one", LocalPort: 1, OriginTokenHash: tokenHash("one"), ExpiresAt: now.Add(time.Hour)}, MaxSessions)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Create(context.Background(), "user_1", "two", 6833, "other"); !errors.Is(err, ErrBusy) {
		t.Fatalf("different concurrent request=%v", err)
	}
}
func TestFailedCleanupRetainsCapacityUntilExpirySweep(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	tunnels := &fakeTunnel{failDelete: true}
	s, store := newService(t, &now, tunnels)
	session, err := s.Create(context.Background(), "user_1", "request_1", 6832, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.End(context.Background(), "user_1", session.ID); err == nil || store.capacity != 1 {
		t.Fatalf("end=%v capacity=%d", err, store.capacity)
	}
	if _, err = s.Create(context.Background(), "user_1", "request_2", 6833, "new"); !errors.Is(err, ErrBusy) {
		t.Fatalf("replacement should remain busy: %v", err)
	}
	now = now.Add(time.Hour)
	tunnels.failDelete = false
	if err = s.SweepExpired(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.capacity != 0 {
		t.Fatalf("expiry sweep did not release confirmed cleanup: %d", store.capacity)
	}
}
func TestServiceEndRejectsWrongOwner(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	s, _ := newService(t, &now, new(fakeTunnel))
	session, err := s.Create(context.Background(), "user_1", "request_1", 6832, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.End(context.Background(), "user_2", session.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong owner=%v", err)
	}
}

func TestServiceRateLimitsDifferentRequestButNotSameRequestReplay(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	s, _ := newService(t, &now, new(fakeTunnel))
	if _, err := s.Create(context.Background(), "user_1", "request_1", 6832, "origin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(context.Background(), "user_1", "request_1", 6832, "origin"); err != nil {
		t.Fatalf("same-request replay=%v", err)
	}
	if _, err := s.Create(context.Background(), "user_1", "request_2", 6833, "origin-2"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("different request=%v", err)
	}
}

func TestServiceAbandonReloadsDurableResourcesButRetainsQuotaUntilReconcile(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	tunnels := &fakeTunnel{failProvision: true}
	s, store := newService(t, &now, tunnels)
	if _, err := s.Create(context.Background(), "user_1", "request_1", 6832, "origin"); err == nil {
		t.Fatal("expected provisioning failure")
	}
	if len(tunnels.deleted) != 1 || tunnels.deleted[0].TunnelID != "tunnel" || tunnels.deleted[0].RouteID != "route" || store.capacity != 1 {
		t.Fatalf("cleanup resources=%+v capacity=%d", tunnels.deleted, store.capacity)
	}
	now = now.Add(time.Hour)
	if err := s.SweepExpired(context.Background()); err != nil || store.capacity != 0 {
		t.Fatalf("reconciled abandon sweep err=%v capacity=%d", err, store.capacity)
	}
}

func TestLostCloudflareCreateResponseNeverFreesReservationBeforeReconcile(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	tunnels := &fakeTunnel{lostProvisionReply: true}
	s, store := newService(t, &now, tunnels)
	if _, err := s.Create(context.Background(), "user_1", "request_1", 6832, "origin"); err == nil {
		t.Fatal("expected lost create response")
	}
	if store.capacity != 1 || len(tunnels.deleted) != 1 || tunnels.deleted[0] != (Resources{}) {
		t.Fatalf("lost create reservation=%d deleted=%+v", store.capacity, tunnels.deleted)
	}
	now = now.Add(time.Hour)
	if err := s.SweepExpired(context.Background()); err != nil || store.capacity != 0 {
		t.Fatalf("exact-name reconciliation sweep err=%v capacity=%d", err, store.capacity)
	}
}

func TestSweepExpiredStopsStartingNewCleanupAfterCancellation(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	tunnels := new(fakeTunnel)
	s, store := newService(t, &now, tunnels)
	first, err := s.Create(context.Background(), "user_1", "request_1", 6832, "origin-1")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(OwnerAdmissionInterval)
	second, err := s.Create(context.Background(), "user_2", "request_2", 6833, "origin-2")
	if err != nil {
		t.Fatal(err)
	}
	_ = first
	_ = second
	now = now.Add(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	tunnels.cancelAfterDelete = cancel
	if err = s.SweepExpired(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("sweep error=%v", err)
	}
	if store.capacity != 1 || len(tunnels.deleted) != 1 {
		t.Fatalf("cancelled sweep capacity=%d tunnel deletes=%d", store.capacity, len(tunnels.deleted))
	}
}

func TestUncertainProvisioningNeverFreesCapacityWithoutReconciliation(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	tunnels := &fakeTunnel{uncertainProvision: true, failDelete: true}
	s, store := newService(t, &now, tunnels)
	if _, err := s.Create(context.Background(), "user_1", "request_1", 6832, "origin"); !errors.Is(err, ErrUncertainCloudflareResources) {
		t.Fatalf("create=%v", err)
	}
	if store.capacity != 1 {
		t.Fatalf("uncertain reservation was freed: %d", store.capacity)
	}
	now = now.Add(time.Hour)
	tunnels.reconcileErr = errors.New("Cloudflare read failed")
	if err := s.SweepExpired(context.Background()); err == nil {
		t.Fatal("expected reconciliation failure")
	}
	if store.capacity != 1 {
		t.Fatalf("expiry sweep freed unreconciled capacity: %d", store.capacity)
	}
	tunnels.reconcileErr = nil
	tunnels.failDelete = false
	if err := s.SweepExpired(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.capacity != 0 {
		t.Fatalf("reconciled expiry cleanup retained capacity: %d", store.capacity)
	}
}

func TestServiceReplacementCleansOldSessionAndGetReturnsNewOne(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	tunnels := new(fakeTunnel)
	s, store := newService(t, &now, tunnels)
	first, err := s.Create(context.Background(), "user_1", "request_1", 6832, "origin-1")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(OwnerAdmissionInterval)
	second, err := s.Create(context.Background(), "user_1", "request_2", 6833, "origin-2")
	if err != nil {
		t.Fatal(err)
	}
	if store.capacity != 1 || store.sessions[first.ID].State != SessionCleaned {
		t.Fatalf("replacement did not complete old cleanup: capacity=%d old=%+v", store.capacity, store.sessions[first.ID])
	}
	active, err := s.Get(context.Background(), "user_1", "space_1")
	if err != nil || active.ID != second.ID || active.ProxyURL != StableProxyURL("user_1") {
		t.Fatalf("active=%+v err=%v", active, err)
	}
}

func TestServiceCreateFailsClosedAtEachAdmissionBoundary(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	newConfigured := func(store Store, spaces SpaceCreator, ids IDGenerator, edge EdgeControl, enabled bool) *Service {
		t.Helper()
		service, err := NewService(Config{Store: store, Spaces: spaces, Tunnels: new(fakeTunnel), Edge: edge, IDs: ids, Now: func() time.Time { return now }, Enabled: enabled})
		if err != nil {
			t.Fatal(err)
		}
		return service
	}
	if _, err := newConfigured(newMemoryStore(), &fakeSpaces{}, &fakeIDs{}, &fakeEdge{}, false).Create(context.Background(), "user_1", "request", 6832, "origin"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled=%v", err)
	}
	if _, err := newConfigured(newMemoryStore(), &fakeSpaces{}, &fakeIDs{}, &fakeEdge{}, true).Create(context.Background(), "user/1", "request", 6832, "origin"); err == nil {
		t.Fatal("invalid owner was accepted")
	}
	if _, err := newConfigured(newMemoryStore(), &fakeSpaces{err: errors.New("Space unavailable")}, &fakeIDs{}, &fakeEdge{}, true).Create(context.Background(), "user_1", "request", 6832, "origin"); err == nil {
		t.Fatal("Space failure was accepted")
	}
	if _, err := newConfigured(newMemoryStore(), &fakeSpaces{}, &fakeIDs{err: errors.New("entropy unavailable")}, &fakeEdge{}, true).Create(context.Background(), "user_1", "request", 6832, "origin"); err == nil {
		t.Fatal("ID generation failure was accepted")
	}
	store := newMemoryStore()
	if _, err := newConfigured(store, &fakeSpaces{}, &fakeIDs{}, &fakeEdge{errPut: errors.New("edge unavailable")}, true).Create(context.Background(), "user_1", "request", 6832, "origin"); err == nil || store.capacity != 0 {
		t.Fatalf("edge failure=%v capacity=%d", err, store.capacity)
	}
}

func TestServiceCleanupStillTearsDownTunnelWhenEdgeDeletionFails(t *testing.T) {
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	tunnels := new(fakeTunnel)
	store := newMemoryStore()
	edge := &fakeEdge{errDelete: errors.New("KV unavailable")}
	service, err := NewService(Config{Store: store, Spaces: &fakeSpaces{}, Tunnels: tunnels, Edge: edge, IDs: &fakeIDs{}, Now: func() time.Time { return now }, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	session, err := service.Create(context.Background(), "user_1", "request", 6832, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if err = service.End(context.Background(), "user_1", session.ID); err == nil {
		t.Fatal("expected edge deletion failure")
	}
	if len(tunnels.deleted) != 1 || tunnels.deleted[0].TunnelID != "tunnel" || store.capacity != 1 {
		t.Fatalf("tunnel cleanup=%+v capacity=%d", tunnels.deleted, store.capacity)
	}
}
