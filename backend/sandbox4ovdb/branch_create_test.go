package sandbox4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestNewBranchServiceAndCreateActivatesBoundedPrivateClone(t *testing.T) {
	store := &createTestStore{}
	provider := &createTestProvider{}
	service, err := NewBranchService(BranchServiceConfig{
		Store: store, Provider: provider, Bootstrap: createTestBootstrap{}, Query: createTestQuery{},
		IDs: fixedIDGenerator{}, SourceProjectID: "project-1", SourceBranchID: "br-source", Policy: DefaultPolicy(),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := service.Create(context.Background(), "user-1", "space-1", "request-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateActive || got.DatasetID != AllSampleDatabases || got.ProjectID != "" || got.BranchID != "" || got.EndpointID != "" {
		t.Fatalf("public sandbox metadata=%+v", got)
	}
	wantLimit, _ := growthLimit(6*1024, DefaultGrowthPercent)
	if got.SampleDatabaseBytes != 6*1024 || got.SampleGrowthLimitBytes != wantLimit {
		t.Fatalf("sample bytes=%d growth limit=%d", got.SampleDatabaseBytes, got.SampleGrowthLimitBytes)
	}
	if !store.activated || provider.created != 1 || store.persistedBranch != "br-child" {
		t.Fatalf("activated=%v create calls=%d persisted branch=%q", store.activated, provider.created, store.persistedBranch)
	}
}

func TestCreateActiveReplayOnlyRefreshesActivity(t *testing.T) {
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	store := &createTestStore{existing: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", RequestID: "request-1", DatasetID: AllSampleDatabases, BranchName: "demodb-user-lease-1", ProjectID: "project-1", BranchID: "br-child", EndpointID: "ep-child", State: StateActive, LastActivityAt: now.Add(-time.Hour)}}
	provider := &createTestProvider{}
	service := &BranchService{store: store, provider: provider, bootstrap: createTestBootstrap{}, query: createTestQuery{}, ids: fixedIDGenerator{}, projectID: "project-1", sourceBranchID: "br-source", policy: DefaultPolicy(), now: func() time.Time { return now }}
	got, err := service.Create(context.Background(), "user-1", "space-1", "request-1")
	if err != nil {
		t.Fatal(err)
	}
	if !got.LastActivityAt.Equal(now) || store.touches != 1 || provider.created != 0 || store.activated {
		t.Fatalf("activity=%s touches=%d provider creates=%d activated=%v", got.LastActivityAt, store.touches, provider.created, store.activated)
	}
}

func TestCreateReconcilesUnknownAcceptedNeonPostByDurableName(t *testing.T) {
	store := &createTestStore{}
	provider := &createTestProvider{createErr: errors.New("response lost"), accepted: true}
	service := testBranchService(store, provider, createTestBootstrap{})
	got, err := service.Create(context.Background(), "user-1", "", "request-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateActive || provider.created != 1 || provider.findCalls != 2 || !store.activated {
		t.Fatalf("state=%q create=%d find=%d activated=%v", got.State, provider.created, provider.findCalls, store.activated)
	}
}

func TestCreateUnresolvedNeonPostRetainsUncertainReservation(t *testing.T) {
	store := &createTestStore{}
	provider := &createTestProvider{createErr: errors.New("response lost")}
	service := testBranchService(store, provider, createTestBootstrap{})
	if _, err := service.Create(context.Background(), "user-1", "", "request-1"); err == nil {
		t.Fatal("expected create to remain pending after an unresolved Neon POST")
	}
	if store.sandbox.State != StateUncertain || store.uncertainReason == "" || store.completed {
		t.Fatalf("state=%q uncertain=%q completed=%v", store.sandbox.State, store.uncertainReason, store.completed)
	}
}

func TestCreateBootstrapFailureImmediatelyDeletesPrivateBranch(t *testing.T) {
	store := &createTestStore{}
	provider := &createTestProvider{}
	service := testBranchService(store, provider, createTestBootstrap{err: errors.New("credential reset failed")})
	if _, err := service.Create(context.Background(), "user-1", "", "request-1"); err == nil {
		t.Fatal("expected writer setup failure")
	}
	if provider.deleted != "br-child" || !store.completed || store.sandbox.State != StateDeleting {
		t.Fatalf("deleted=%q completed=%v state=%q", provider.deleted, store.completed, store.sandbox.State)
	}
}

func TestSweepExpiredDeletesKnownChildAndCompletesReservation(t *testing.T) {
	old := time.Now().Add(-DefaultInactiveLifetime - time.Minute)
	store := &createTestStore{expired: []Sandbox{{ID: "sandbox-old", OwnerUserID: "user-old", ProjectID: "project-1", BranchID: "br-child", EndpointID: "ep-child", BranchName: "demodb-user-old", State: StateActive, CreatedAt: old, LastActivityAt: old}}}
	provider := &createTestProvider{branch: NeonBranch{ID: "br-child", ProjectID: "project-1", Name: "demodb-user-old", State: "ready"}}
	service := testBranchService(store, provider, createTestBootstrap{})
	if err := service.SweepExpired(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if provider.deleted != "br-child" || !store.completed {
		t.Fatalf("deleted=%q completed=%v", provider.deleted, store.completed)
	}
}

func TestBranchServiceRejectsInvalidConstructionAndCreateIdentity(t *testing.T) {
	if _, err := NewBranchService(BranchServiceConfig{}); err == nil {
		t.Fatal("accepted missing branch service dependencies")
	}
	if _, err := NewBranchService(BranchServiceConfig{Store: &createTestStore{}, Provider: &createTestProvider{}, Bootstrap: createTestBootstrap{}, Query: createTestQuery{}, SourceProjectID: "project-1", SourceBranchID: "br-source", Policy: Policy{IdleTTL: time.Hour, GrowthPercent: 101, MinComputeUnits: .25, MaxComputeUnits: .25, MaxSandboxes: 1, ProvisionTimeout: time.Minute}}); err == nil {
		t.Fatal("accepted invalid branch service policy")
	}
	store := &createTestStore{}
	service := testBranchService(store, &createTestProvider{}, createTestBootstrap{})
	for _, tc := range []struct{ owner, space, request string }{
		{"", "", "request-1"},
		{"user-1", "space invalid", "request-1"},
		{"user-1", "", "bad/request"},
	} {
		if _, err := service.Create(context.Background(), tc.owner, tc.space, tc.request); err == nil {
			t.Fatalf("accepted invalid create identity owner=%q space=%q request=%q", tc.owner, tc.space, tc.request)
		}
	}
	if store.sandbox.ID != "" {
		t.Fatalf("invalid identity reserved sandbox %q", store.sandbox.ID)
	}
}

func TestCreateRejectsBusyReservationAndMismatchedProject(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store *createTestStore
		want  error
	}{
		{name: "reserve error", store: &createTestStore{reserveErr: ErrSandboxBusy}, want: ErrSandboxBusy},
		{name: "busy state", store: &createTestStore{reservedState: StateDeleting}, want: ErrSandboxBusy},
		{name: "project mismatch", store: &createTestStore{reservedProject: "other-project"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := testBranchService(tc.store, &createTestProvider{}, createTestBootstrap{})
			_, err := service.Create(context.Background(), "user-1", "", "request-1")
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("Create error=%v want=%v", err, tc.want)
			}
			if tc.name == "project mismatch" && err.Error() != "sandbox source project does not match configured Neon project" {
				t.Fatalf("project mismatch error=%v", err)
			}
		})
	}
}

func TestCreateFailsClosedOnIncompleteAndInvalidSizeBaselines(t *testing.T) {
	for _, tc := range []struct {
		name      string
		bootstrap createTestBootstrap
	}{
		{name: "missing database", bootstrap: createTestBootstrap{sizes: map[string]int64{"chinook": 12}}},
		{name: "zero size", bootstrap: createTestBootstrap{size: -1}},
		{name: "overflow", bootstrap: createTestBootstrap{size: int64(^uint64(0) >> 1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &createTestStore{}
			service := testBranchService(store, &createTestProvider{}, tc.bootstrap)
			if _, err := service.Create(context.Background(), "user-1", "", "request-1"); err == nil {
				t.Fatal("expected invalid baseline to fail closed")
			}
			if store.sandbox.State != StateUncertain || store.uncertainReason == "" || store.completed {
				t.Fatalf("state=%q uncertain=%q completed=%v", store.sandbox.State, store.uncertainReason, store.completed)
			}
		})
	}
}

func TestCreatePreservesReservationAcrossProviderAndPersistenceFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*createTestStore, *createTestProvider)
	}{
		{name: "reconcile lookup failure", setup: func(_ *createTestStore, p *createTestProvider) { p.findErr = errors.New("lookup failed") }},
		{name: "branch resource failure", setup: func(s *createTestStore, p *createTestProvider) {
			s.existing = Sandbox{ID: "sandbox-existing", OwnerUserID: "user-1", RequestID: "request-1", ProjectID: "project-1", BranchID: "br-child", EndpointID: "ep-child", BranchName: "demodb-user-existing", State: StatePending}
			p.resourcesErr = errors.New("resource failed")
		}},
		{name: "resource persistence failure", setup: func(s *createTestStore, _ *createTestProvider) { s.persistErr = errors.New("persist failed") }},
		{name: "missing endpoint", setup: func(_ *createTestStore, p *createTestProvider) { p.missingEndpoint = true }},
		{name: "ready lookup failure", setup: func(_ *createTestStore, p *createTestProvider) { p.getErr = errors.New("not ready") }},
		{name: "activation persistence failure", setup: func(s *createTestStore, _ *createTestProvider) { s.activateErr = errors.New("activate failed") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, provider := &createTestStore{}, &createTestProvider{}
			tc.setup(store, provider)
			service := testBranchService(store, provider, createTestBootstrap{})
			if tc.name == "ready lookup failure" {
				service.policy.ProvisionTimeout = -time.Second
			}
			if _, err := service.Create(context.Background(), "user-1", "", "request-1"); err == nil {
				t.Fatal("expected setup failure")
			}
			if store.completed || store.sandbox.State == StateActive {
				t.Fatalf("failed setup released or activated reservation: %+v", store.sandbox)
			}
		})
	}
}

func TestNewBranchServiceUsesDefaultsAndRejectsInvalidSourceIDs(t *testing.T) {
	base := BranchServiceConfig{Store: &createTestStore{}, Provider: &createTestProvider{}, Bootstrap: createTestBootstrap{}, Query: createTestQuery{}, SourceProjectID: "project-1", SourceBranchID: "br-source"}
	service, err := NewBranchService(base)
	if err != nil {
		t.Fatal(err)
	}
	if service.ids == nil || service.now == nil || service.policy != DefaultPolicy() {
		t.Fatalf("defaults not populated: %+v", service)
	}
	base.SourceProjectID = "bad/id"
	if _, err = NewBranchService(base); err == nil {
		t.Fatal("accepted invalid source project id")
	}
	base.SourceProjectID, base.SourceBranchID = "project-1", "bad/id"
	if _, err = NewBranchService(base); err == nil {
		t.Fatal("accepted invalid source branch id")
	}
}

func TestGetRefreshesOnlyPositiveMatchingBranchMetric(t *testing.T) {
	store := &createTestStore{sandbox: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", ProjectID: "project-1", BranchID: "br-child", EndpointID: "ep-child", BranchName: "demodb-user-lease-1", State: StateActive}}
	provider := &createTestProvider{branch: NeonBranch{ID: "br-child", ProjectID: "project-1", Name: "demodb-user-lease-1", State: "ready", LogicalSize: 4096}}
	service := testBranchService(store, provider, createTestBootstrap{})
	got, err := service.Get(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.BranchLogicalBytes != 4096 || store.sandbox.BranchLogicalBytes != 4096 || got.BranchID != "" {
		t.Fatalf("refreshed public sandbox=%+v stored metric=%d", got, store.sandbox.BranchLogicalBytes)
	}
	provider.branch.Name = "wrong-branch"
	if _, err = service.Get(context.Background(), "user-1"); err == nil {
		t.Fatal("accepted mismatched branch metric response")
	}
}

func TestWaitReadyReturnsContextCancellationAndUnreadyTimeout(t *testing.T) {
	provider := &createTestProvider{getErr: errors.New("provider unavailable")}
	service := testBranchService(&createTestStore{}, provider, createTestBootstrap{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := service.waitReady(ctx, "br-child"); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitReady error=%v", err)
	}
	service.policy.ProvisionTimeout = -time.Second
	if _, err := service.waitReady(context.Background(), "br-child"); err == nil {
		t.Fatal("unready branch did not time out")
	}
}

func TestExecuteEnforcesOwnershipLeaseAndCleanupBeforeQuery(t *testing.T) {
	queryCalls := 0
	for _, tc := range []struct {
		name        string
		database    string
		state       State
		beginErr    error
		touchErr    error
		queryErr    error
		wantQueries int
		wantEnds    int
	}{
		{name: "unsupported database", database: "private", state: StateActive},
		{name: "inactive", database: "chinook", state: StatePending},
		{name: "lease collision", database: "chinook", state: StateActive, beginErr: ErrSandboxBusy},
		{name: "touch failure", database: "chinook", state: StateActive, touchErr: errors.New("store unavailable"), wantEnds: 1},
		{name: "query failure releases lease", database: "chinook", state: StateActive, queryErr: errors.New("query rejected"), wantQueries: 1, wantEnds: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queryCalls = 0
			store := &createTestStore{sandbox: Sandbox{ID: "sandbox-1", OwnerUserID: "user-1", State: tc.state}}
			store.beginErr, store.touchErr = tc.beginErr, tc.touchErr
			query := createTestQuery{err: tc.queryErr, calls: &queryCalls}
			service := testBranchService(store, &createTestProvider{}, createTestBootstrap{})
			service.query = query
			_, err := service.Execute(context.Background(), "user-1", tc.database, "SELECT 1", nil)
			if err == nil {
				t.Fatal("expected execution failure")
			}
			if queryCalls != tc.wantQueries || store.ends != tc.wantEnds {
				t.Fatalf("query calls=%d want=%d EndQuery calls=%d want=%d", queryCalls, tc.wantQueries, store.ends, tc.wantEnds)
			}
		})
	}
}

func testBranchService(store *createTestStore, provider *createTestProvider, bootstrap createTestBootstrap) *BranchService {
	return &BranchService{store: store, provider: provider, bootstrap: bootstrap, query: createTestQuery{}, ids: fixedIDGenerator{}, projectID: "project-1", sourceBranchID: "br-source", policy: DefaultPolicy(), now: time.Now}
}

type createTestStore struct {
	BranchStore
	sandbox          Sandbox
	existing         Sandbox
	expired          []Sandbox
	activated        bool
	completed        bool
	touches          int
	persistedBranch  string
	uncertainReason  string
	reserveErr       error
	reservedState    State
	reservedProject  string
	beginErr         error
	touchErr         error
	persistErr       error
	failPersistAfter int
	persistCalls     int
	activateErr      error
	ends             int
}

func (s *createTestStore) Reserve(_ context.Context, candidate Sandbox, _ int) (Sandbox, bool, error) {
	if s.reserveErr != nil {
		return Sandbox{}, false, s.reserveErr
	}
	if s.reservedState != "" {
		candidate.State = s.reservedState
	}
	if s.reservedProject != "" {
		candidate.ProjectID = s.reservedProject
	}
	if s.existing.ID != "" {
		return s.existing, true, nil
	}
	s.sandbox = candidate
	return candidate, false, nil
}
func (s *createTestStore) PersistBranchResources(_ context.Context, _, id, projectID, branchID, endpointID string, size int64) error {
	s.persistCalls++
	if s.persistErr != nil || (s.failPersistAfter > 0 && s.persistCalls > s.failPersistAfter) {
		if s.persistErr != nil {
			return s.persistErr
		}
		return errors.New("persist failed")
	}
	s.persistedBranch = branchID
	s.sandbox.ID, s.sandbox.ProjectID, s.sandbox.BranchID, s.sandbox.EndpointID, s.sandbox.BranchLogicalBytes = id, projectID, branchID, endpointID, size
	return nil
}
func (s *createTestStore) MarkUncertain(_ context.Context, _, _ string, reason string) error {
	s.sandbox.State, s.uncertainReason = StateUncertain, reason
	return nil
}
func (s *createTestStore) ActivateBranch(_ context.Context, _, _ string, _ map[string]int64, _, _ int64) error {
	if s.activateErr != nil {
		return s.activateErr
	}
	s.activated, s.sandbox.State = true, StateActive
	return nil
}
func (s *createTestStore) LoadOwner(context.Context, string) (Sandbox, error) { return s.sandbox, nil }
func (s *createTestStore) Touch(_ context.Context, _ string, at time.Time) error {
	if s.touchErr != nil {
		return s.touchErr
	}
	s.touches++
	s.existing.LastActivityAt = at
	return nil
}
func (s *createTestStore) BeginQuery(context.Context, string, string, string, time.Time, time.Duration) error {
	return s.beginErr
}
func (s *createTestStore) EndQuery(context.Context, string, string, string) error {
	s.ends++
	return nil
}
func (s *createTestStore) BeginDelete(_ context.Context, _, _ string) (Sandbox, error) {
	if s.sandbox.ID == "" && len(s.expired) > 0 {
		s.sandbox = s.expired[0]
	}
	s.sandbox.State = StateDeleting
	return s.sandbox, nil
}
func (s *createTestStore) CompleteDelete(context.Context, string, string) error {
	s.completed = true
	return nil
}
func (s *createTestStore) RecordCleanupFailure(context.Context, string, string, error) error {
	return nil
}
func (s *createTestStore) Expired(context.Context, time.Time, time.Time, int) ([]Sandbox, error) {
	return s.expired, nil
}

type createTestProvider struct {
	branch          NeonBranch
	resources       NeonBranchResources
	found           bool
	createErr       error
	getErr          error
	created         int
	findCalls       int
	deleted         string
	accepted        bool
	findErr         error
	resourcesErr    error
	missingEndpoint bool
}

func (p *createTestProvider) CreateChildBranch(_ context.Context, project, _, name string, _, _ float64) (NeonBranchResources, error) {
	p.created++
	p.branch = NeonBranch{ID: "br-child", ProjectID: project, Name: name, State: "ready"}
	endpointID := "ep-child"
	if p.missingEndpoint {
		endpointID = ""
	}
	p.resources = NeonBranchResources{BranchID: p.branch.ID, ProjectID: project, EndpointID: endpointID, EndpointHost: "ep-child.us-east-2.aws.neon.tech"}
	p.found = p.createErr == nil || p.accepted
	return p.resources, p.createErr
}
func (p *createTestProvider) FindBranchByName(_ context.Context, _, name string) (NeonBranch, bool, error) {
	p.findCalls++
	if p.findErr != nil {
		return NeonBranch{}, false, p.findErr
	}
	if p.branch.Name != "" {
		p.branch.Name = name
	}
	return p.branch, p.found && p.branch.ID != "", nil
}
func (p *createTestProvider) BranchResources(_ context.Context, project, branch string) (NeonBranchResources, error) {
	if p.resourcesErr != nil {
		return NeonBranchResources{}, p.resourcesErr
	}
	if p.resources.BranchID == "" {
		p.resources = NeonBranchResources{BranchID: branch, ProjectID: project, EndpointID: "ep-child", EndpointHost: "ep-child.us-east-2.aws.neon.tech"}
	}
	return p.resources, nil
}
func (p *createTestProvider) GetBranch(_ context.Context, project, branch string) (NeonBranch, error) {
	if p.getErr != nil {
		return NeonBranch{}, p.getErr
	}
	if p.branch.ID == branch {
		if p.missingEndpoint {
			p.resources.EndpointID = ""
		}
		return p.branch, nil
	}
	return NeonBranch{}, &neonAPIError{Status: 404, Method: "GET"}
}
func (p *createTestProvider) DeleteBranch(_ context.Context, _, branch string) error {
	p.deleted = branch
	return nil
}

type createTestBootstrap struct {
	err   error
	sizes map[string]int64
	size  int64
}

func (b createTestBootstrap) PrepareWriter(context.Context, NeonBranchResources, string, []string) (databaseSizeSnapshot, error) {
	if b.err != nil {
		return databaseSizeSnapshot{}, b.err
	}
	if b.sizes != nil {
		return databaseSizeSnapshot{Sizes: b.sizes}, nil
	}
	sizes := make(map[string]int64, len(SampleDatabaseIDs))
	for _, database := range SampleDatabaseIDs {
		sizes[database] = 1024
		if b.size != 0 {
			sizes[database] = b.size
		}
	}
	return databaseSizeSnapshot{Sizes: sizes}, nil
}

type createTestQuery struct {
	err   error
	calls *int
}

func (q createTestQuery) Execute(context.Context, Sandbox, string, string, []any) (QueryResponse, error) {
	if q.calls != nil {
		*q.calls++
	}
	return QueryResponse{}, q.err
}
