package sandbox4ovdb

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

func TestGrowthLimitUsesCeilingAndRejectsOverflow(t *testing.T) {
	got, err := growthLimit(300_081_152, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got != 330_089_268 {
		t.Fatalf("growth limit=%d want 330089268", got)
	}
	got, err = growthLimit(1, 10)
	if err != nil || got != 2 {
		t.Fatalf("small growth limit=%d err=%v", got, err)
	}
	if _, err = growthLimit(math.MaxInt64, 10); err == nil {
		t.Fatal("accepted overflowing growth cap")
	}
}

func TestShouldExpireUsesShortInitializationCleanupAndSevenDayActiveIdle(t *testing.T) {
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	idleCutoff := now.Add(-7 * 24 * time.Hour)
	initializationCutoff := now.Add(-SandboxInitializationCleanupTTL)
	for _, tc := range []struct {
		name string
		item Sandbox
		want bool
	}{
		{"active idle", Sandbox{State: StateActive, LastActivityAt: idleCutoff}, true},
		{"active recent", Sandbox{State: StateActive, CreatedAt: now.Add(-30 * 24 * time.Hour), LastActivityAt: now}, false},
		{"pending stuck", Sandbox{State: StatePending, CreatedAt: initializationCutoff}, true},
		{"uncertain recent", Sandbox{State: StateUncertain, CreatedAt: now.Add(-time.Minute)}, false},
		{"deleting old", Sandbox{State: StateDeleting, CreatedAt: now.Add(-time.Hour)}, true},
		{"unknown state", Sandbox{State: "other", CreatedAt: now.Add(-time.Hour)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldExpire(tc.item, idleCutoff, initializationCutoff); got != tc.want {
				t.Fatalf("ShouldExpire=%t want %t", got, tc.want)
			}
		})
	}
}

func TestWaitReadyAcceptsUnknownLogicalSize(t *testing.T) {
	provider := &deleteBranchProvider{branch: NeonBranch{ID: "br-ready", ProjectID: "project-1", Name: "demodb-user-ready", State: "ready", LogicalSize: 0}}
	service := &BranchService{provider: provider, projectID: "project-1", policy: Policy{ProvisionTimeout: time.Minute}, now: time.Now}
	got, err := service.waitReady(context.Background(), "br-ready")
	if err != nil || got.LogicalSize != 0 {
		t.Fatalf("ready branch with unknown logical size got=%+v err=%v", got, err)
	}
}

func TestExecuteBoundsAdmissionAndQueryWithOneDeadline(t *testing.T) {
	store := &executionStore{sandbox: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", ProjectID: "project-1", BranchID: "br-1", State: StateActive}}
	query := &deadlineSandboxQuery{}
	service := &BranchService{store: store, query: query, ids: fixedIDGenerator{}, now: time.Now}
	started := time.Now()
	if _, err := service.Execute(context.Background(), "user-1", "chinook", "SELECT 1", nil); err != nil {
		t.Fatal(err)
	}
	maxDeadline := started.Add(QueryTimeout + time.Second)
	for name, deadline := range map[string]time.Time{"admission": store.admissionDeadline, "activity": store.activityDeadline, "query": query.deadline} {
		if deadline.IsZero() || deadline.After(maxDeadline) {
			t.Errorf("%s deadline=%s; expected a common <=10s deadline", name, deadline)
		}
	}
	if !store.cleanupDeadline.After(time.Now()) || store.cleanupDeadline.After(time.Now().Add(2*time.Second)) {
		t.Fatalf("cleanup deadline was not freshly bounded: %s", store.cleanupDeadline)
	}
}

type fixedIDGenerator struct{}

func (fixedIDGenerator) NewID() (string, error) { return "lease-1", nil }

type executionStore struct {
	BranchStore
	sandbox           Sandbox
	admissionDeadline time.Time
	activityDeadline  time.Time
	cleanupDeadline   time.Time
}

func (s *executionStore) LoadOwner(ctx context.Context, _ string) (Sandbox, error) {
	s.admissionDeadline, _ = ctx.Deadline()
	return s.sandbox, nil
}
func (s *executionStore) BeginQuery(ctx context.Context, _, _, _ string, _ time.Time, _ time.Duration) error {
	s.admissionDeadline, _ = ctx.Deadline()
	return nil
}
func (s *executionStore) Touch(ctx context.Context, _ string, _ time.Time) error {
	s.activityDeadline, _ = ctx.Deadline()
	return nil
}
func (s *executionStore) EndQuery(ctx context.Context, _, _, _ string) error {
	s.cleanupDeadline, _ = ctx.Deadline()
	return nil
}

type deadlineSandboxQuery struct{ deadline time.Time }

func (q *deadlineSandboxQuery) Execute(ctx context.Context, _ Sandbox, _, _ string, _ []any) (QueryResponse, error) {
	q.deadline, _ = ctx.Deadline()
	return QueryResponse{}, nil
}

func TestDeleteReconcilesUncertainCreateBeforeReleasingReservation(t *testing.T) {
	provider := &deleteBranchProvider{branch: NeonBranch{ID: "br-owned", ProjectID: "project-1", Name: "demodb-user-random"}, found: true}
	store := &deleteBranchStore{sandbox: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", ProjectID: "project-1", BranchName: "demodb-user-random", State: StateUncertain}}
	service := &BranchService{store: store, provider: provider, projectID: "project-1"}
	if err := service.Delete(context.Background(), "user-1"); err != nil {
		t.Fatal(err)
	}
	if provider.deletedID != "br-owned" || !store.completed {
		t.Fatalf("deleted=%q completed=%v; uncertain owned branch must be removed before reservation", provider.deletedID, store.completed)
	}
}

func TestDeleteRetainsUncertainReservationWhenBranchCannotBeReconciled(t *testing.T) {
	provider := &deleteBranchProvider{findErr: errors.New("offline")}
	store := &deleteBranchStore{sandbox: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", ProjectID: "project-1", BranchName: "demodb-user-random", State: StateUncertain}}
	service := &BranchService{store: store, provider: provider, projectID: "project-1"}
	if err := service.Delete(context.Background(), "user-1"); err == nil {
		t.Fatal("expected reconciliation error")
	}
	if store.completed || store.cleanupFailure == nil || provider.deletedID != "" {
		t.Fatalf("completed=%v cleanupFailure=%v deleted=%q; reservation must remain until branch ownership is reconciled", store.completed, store.cleanupFailure, provider.deletedID)
	}
}

func TestDeleteUsesDurableBranchIDWhenNameSearchOmitsChild(t *testing.T) {
	provider := &deleteBranchProvider{branch: NeonBranch{ID: "br-owned", ProjectID: "project-1", Name: "demodb-user-random"}, found: false}
	store := &deleteBranchStore{sandbox: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", ProjectID: "project-1", BranchID: "br-owned", BranchName: "demodb-user-random", State: StateActive}}
	service := &BranchService{store: store, provider: provider, projectID: "project-1"}
	if err := service.Delete(context.Background(), "user-1"); err != nil {
		t.Fatal(err)
	}
	if provider.getCalls != 1 || provider.deletedID != "br-owned" || !store.completed {
		t.Fatalf("GET calls=%d deleted=%q completed=%v", provider.getCalls, provider.deletedID, store.completed)
	}
}

func TestDeleteDoesNotReleaseKnownBranchWhenGetFails(t *testing.T) {
	provider := &deleteBranchProvider{getErr: errors.New("temporary API error")}
	store := &deleteBranchStore{sandbox: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", ProjectID: "project-1", BranchID: "br-owned", BranchName: "demodb-user-random", State: StateActive}}
	service := &BranchService{store: store, provider: provider, projectID: "project-1"}
	if err := service.Delete(context.Background(), "user-1"); err == nil {
		t.Fatal("expected failure to confirm the durable branch ID")
	}
	if store.completed || store.cleanupFailure == nil || provider.deletedID != "" {
		t.Fatalf("completed=%v cleanupFailure=%v deleted=%q", store.completed, store.cleanupFailure, provider.deletedID)
	}
}

func TestDeleteUnknownBranchRetainsReservationUntilProvisioningGrace(t *testing.T) {
	now := time.Now().UTC()
	provider := &deleteBranchProvider{found: false}
	store := &deleteBranchStore{sandbox: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", ProjectID: "project-1", BranchName: "demodb-user-random", CreatedAt: now.Add(-20 * time.Minute), State: StateUncertain}}
	service := &BranchService{store: store, provider: provider, projectID: "project-1", now: func() time.Time { return now }}
	if err := service.Delete(context.Background(), "user-1"); err == nil {
		t.Fatal("expected absence grace to retain uncertain reservation")
	}
	if store.completed || store.cleanupFailure == nil {
		t.Fatalf("completed=%v cleanupFailure=%v", store.completed, store.cleanupFailure)
	}
	store.sandbox.CreatedAt = now.Add(-UnknownBranchAbsenceGrace - time.Second)
	if err := service.Delete(context.Background(), "user-1"); err != nil {
		t.Fatal(err)
	}
	if !store.completed {
		t.Fatal("reservation was not released after the branch-create timeout plus safety grace")
	}
}

func TestStatusReadDoesNotRefreshSandboxActivity(t *testing.T) {
	lastActivity := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	store := &statusReadStore{sandbox: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", ProjectID: "project-1", BranchID: "br-1", BranchName: "demodb-user-random", State: StateActive, LastActivityAt: lastActivity, BranchLogicalBytes: 100}}
	provider := &deleteBranchProvider{branch: NeonBranch{ID: "br-1", ProjectID: "project-1", Name: "demodb-user-random", State: "ready", LogicalSize: 100}}
	service := &BranchService{store: store, provider: provider, projectID: "project-1", now: func() time.Time { return lastActivity.Add(24 * time.Hour) }}
	got, err := service.Get(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if store.touches != 0 || !got.LastActivityAt.Equal(lastActivity) {
		t.Fatalf("status read refreshed activity: touches=%d lastActivity=%s", store.touches, got.LastActivityAt)
	}
}

type deleteBranchProvider struct {
	branch    NeonBranch
	found     bool
	findErr   error
	getErr    error
	getCalls  int
	deletedID string
}

func (p *deleteBranchProvider) CreateChildBranch(context.Context, string, string, string, float64, float64) (NeonBranchResources, error) {
	return NeonBranchResources{}, errors.New("not used")
}
func (p *deleteBranchProvider) FindBranchByName(context.Context, string, string) (NeonBranch, bool, error) {
	return p.branch, p.found, p.findErr
}
func (p *deleteBranchProvider) BranchResources(context.Context, string, string) (NeonBranchResources, error) {
	return NeonBranchResources{}, errors.New("not used")
}
func (p *deleteBranchProvider) GetBranch(_ context.Context, _, branchID string) (NeonBranch, error) {
	p.getCalls++
	if p.getErr != nil {
		return NeonBranch{}, p.getErr
	}
	if p.branch.ID == branchID {
		return p.branch, nil
	}
	if p.branch.ID != "" {
		return NeonBranch{}, &neonAPIError{Status: 404, Method: "GET"}
	}
	return NeonBranch{}, errors.New("not used")
}
func (p *deleteBranchProvider) CreateWriterRole(context.Context, string, string, string) error {
	return errors.New("not used")
}
func (p *deleteBranchProvider) DeleteBranch(_ context.Context, _, branchID string) error {
	p.deletedID = branchID
	return nil
}

type deleteBranchStore struct {
	sandbox        Sandbox
	completed      bool
	cleanupFailure error
}

type statusReadStore struct {
	BranchStore
	sandbox Sandbox
	touches int
}

func (s *statusReadStore) LoadOwner(context.Context, string) (Sandbox, error) { return s.sandbox, nil }
func (s *statusReadStore) PersistBranchResources(context.Context, string, string, string, string, string, int64) error {
	return nil
}
func (s *statusReadStore) Touch(context.Context, string, time.Time) error {
	s.touches++
	return nil
}

func (s *deleteBranchStore) Reserve(context.Context, Sandbox, int) (Sandbox, bool, error) {
	return Sandbox{}, false, errors.New("not used")
}
func (s *deleteBranchStore) PersistBranchResources(context.Context, string, string, string, string, string, int64) error {
	return errors.New("not used")
}
func (s *deleteBranchStore) MarkUncertain(context.Context, string, string, string) error {
	return errors.New("not used")
}
func (s *deleteBranchStore) ActivateBranch(context.Context, string, string, map[string]int64, int64, int64) error {
	return errors.New("not used")
}
func (s *deleteBranchStore) LoadOwner(context.Context, string) (Sandbox, error) {
	return s.sandbox, nil
}
func (s *deleteBranchStore) Touch(context.Context, string, time.Time) error { return nil }
func (s *deleteBranchStore) BeginQuery(context.Context, string, string, string, time.Time, time.Duration) error {
	return errors.New("not used")
}
func (s *deleteBranchStore) EndQuery(context.Context, string, string, string) error { return nil }
func (s *deleteBranchStore) BeginDelete(context.Context, string, string) (Sandbox, error) {
	s.sandbox.State = StateDeleting
	return s.sandbox, nil
}
func (s *deleteBranchStore) CompleteDelete(context.Context, string, string) error {
	s.completed = true
	return nil
}
func (s *deleteBranchStore) RecordCleanupFailure(_ context.Context, _ string, _ string, err error) error {
	s.cleanupFailure = err
	return nil
}
func (s *deleteBranchStore) Expired(context.Context, time.Time, time.Time, int) ([]Sandbox, error) {
	return nil, errors.New("not used")
}
