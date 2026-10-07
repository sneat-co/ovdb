package sandbox4ovdb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

const (
	AllSampleDatabases = "all"
	QueryLeaseOverhead = 10 * time.Second
)

var SampleDatabaseIDs = []string{"adventureworks", "chinook", "employees", "northwind", "pubs", "sakila"}

type BranchProvider interface {
	CreateChildBranch(context.Context, string, string, string, float64, float64) (NeonBranchResources, error)
	FindBranchByName(context.Context, string, string) (NeonBranch, bool, error)
	BranchResources(context.Context, string, string) (NeonBranchResources, error)
	GetBranch(context.Context, string, string) (NeonBranch, error)
	DeleteBranch(context.Context, string, string) error
}

type BranchBootstrap interface {
	PrepareWriter(context.Context, NeonBranchResources, string, []string) (databaseSizeSnapshot, error)
}

type databaseSizeSnapshot struct {
	Sizes         map[string]int64
	BranchLogical int64
}

type BranchQuery interface {
	Execute(context.Context, Sandbox, string, string, []any) (QueryResponse, error)
}

type BranchStore interface {
	Store
	PersistBranchResources(context.Context, string, string, string, string, string, int64) error
	ActivateBranch(context.Context, string, string, map[string]int64, int64, int64) error
	BeginQuery(context.Context, string, string, string, time.Time, time.Duration) error
	EndQuery(context.Context, string, string, string) error
}

type BranchServiceConfig struct {
	Store           BranchStore
	Provider        BranchProvider
	Bootstrap       BranchBootstrap
	Query           BranchQuery
	IDs             IDGenerator
	SourceProjectID string
	SourceBranchID  string
	Policy          Policy
	Now             func() time.Time
}

type BranchService struct {
	store                     BranchStore
	provider                  BranchProvider
	bootstrap                 BranchBootstrap
	query                     BranchQuery
	ids                       IDGenerator
	projectID, sourceBranchID string
	policy                    Policy
	now                       func() time.Time
}

func NewBranchService(c BranchServiceConfig) (*BranchService, error) {
	if c.Store == nil || c.Provider == nil || c.Bootstrap == nil || c.Query == nil || !validNeonID(c.SourceProjectID) || !validNeonID(c.SourceBranchID) {
		return nil, errors.New("writable demo branch dependencies and source IDs are required")
	}
	if c.IDs == nil {
		c.IDs = randomIDGenerator{}
	}
	if c.Policy == (Policy{}) {
		c.Policy = DefaultPolicy()
	}
	if err := c.Policy.Validate(); err != nil {
		return nil, err
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &BranchService{store: c.Store, provider: c.Provider, bootstrap: c.Bootstrap, query: c.Query, ids: c.IDs, projectID: c.SourceProjectID, sourceBranchID: c.SourceBranchID, policy: c.Policy, now: c.Now}, nil
}

func (s *BranchService) Create(ctx context.Context, ownerID, spaceID, requestID string) (Sandbox, error) {
	if !safeOwnerID.MatchString(ownerID) || (spaceID != "" && !safeOwnerID.MatchString(spaceID)) || !safeRequestID.MatchString(requestID) {
		return Sandbox{}, errors.New("a registered owner, Space, and idempotency key are required")
	}
	id, err := s.ids.NewID()
	if err != nil {
		return Sandbox{}, err
	}
	now := s.now().UTC()
	candidate := Sandbox{ID: id, OwnerUserID: ownerID, SpaceID: spaceID, DatasetID: AllSampleDatabases, RequestID: requestID, BranchName: "demodb-user-" + id, ProjectID: s.projectID, State: StatePending, CreatedAt: now, LastActivityAt: now}
	sandbox, replay, err := s.store.Reserve(ctx, candidate, s.policy.MaxSandboxes)
	if err != nil {
		return Sandbox{}, err
	}
	if replay && sandbox.State == StateActive {
		now = s.now().UTC()
		if err = s.store.Touch(ctx, sandbox.ID, now); err != nil {
			return Sandbox{}, err
		}
		sandbox.LastActivityAt = now
		return s.publicMetadata(sandbox), nil
	}
	if sandbox.State != StatePending && sandbox.State != StateUncertain {
		return Sandbox{}, ErrSandboxBusy
	}
	if sandbox.ProjectID != s.projectID {
		return Sandbox{}, errors.New("sandbox source project does not match configured Neon project")
	}
	var resources NeonBranchResources
	if sandbox.BranchID != "" {
		resources, err = s.provider.BranchResources(ctx, s.projectID, sandbox.BranchID)
		if err != nil {
			return Sandbox{}, err
		}
	} else {
		branch, found, findErr := s.provider.FindBranchByName(ctx, s.projectID, sandbox.BranchName)
		if findErr != nil {
			_ = s.store.MarkUncertain(ctx, ownerID, sandbox.ID, "Neon branch reconciliation failed")
			return Sandbox{}, findErr
		}
		if found {
			resources, err = s.provider.BranchResources(ctx, s.projectID, branch.ID)
		} else {
			resources, err = s.provider.CreateChildBranch(ctx, s.projectID, s.sourceBranchID, sandbox.BranchName, s.policy.MinComputeUnits, s.policy.MaxComputeUnits)
			if err != nil {
				// An accepted create whose response was lost is recovered only by
				// matching the random durable name, never retried blindly.
				branch, found, findErr = s.provider.FindBranchByName(ctx, s.projectID, sandbox.BranchName)
				if findErr == nil && found {
					resources, err = s.provider.BranchResources(ctx, s.projectID, branch.ID)
				}
				if err != nil || !found {
					_ = s.store.MarkUncertain(ctx, ownerID, sandbox.ID, "Neon branch create outcome is uncertain")
					return Sandbox{}, errors.New("sandbox creation is pending safe Neon reconciliation")
				}
			}
		}
		if err != nil {
			return Sandbox{}, err
		}
		if err = s.store.PersistBranchResources(ctx, ownerID, sandbox.ID, s.projectID, resources.BranchID, resources.EndpointID, resources.LogicalSize); err != nil {
			return Sandbox{}, err
		}
		sandbox.BranchID, sandbox.EndpointID, sandbox.BranchLogicalBytes = resources.BranchID, resources.EndpointID, resources.LogicalSize
	}
	if resources.BranchID == "" || resources.EndpointID == "" {
		return Sandbox{}, errors.New("neon child branch has no read-write endpoint")
	}
	ready, err := s.waitReady(ctx, sandbox.BranchID)
	if err != nil {
		_ = s.store.MarkUncertain(ctx, ownerID, sandbox.ID, "branch is not ready")
		return Sandbox{}, err
	}
	if ready.LogicalSize > 0 {
		resources.LogicalSize = ready.LogicalSize
		if err = s.store.PersistBranchResources(ctx, ownerID, sandbox.ID, s.projectID, resources.BranchID, resources.EndpointID, resources.LogicalSize); err != nil {
			return Sandbox{}, err
		}
	}
	snapshot, err := s.bootstrap.PrepareWriter(ctx, resources, WriterRoleName, SampleDatabaseIDs)
	if err != nil {
		if cleanupErr := s.cleanupFailedCreate(ownerID, sandbox); cleanupErr != nil {
			return Sandbox{}, errors.New("sandbox writer setup failed; private branch cleanup remains pending")
		}
		return Sandbox{}, errors.New("sandbox writer setup failed and the private branch was removed")
	}
	if len(snapshot.Sizes) != len(SampleDatabaseIDs) {
		_ = s.store.MarkUncertain(ctx, ownerID, sandbox.ID, "branch size baseline is incomplete")
		return Sandbox{}, errors.New("sandbox branch size measurement is incomplete")
	}
	var total int64
	for _, db := range SampleDatabaseIDs {
		size, ok := snapshot.Sizes[db]
		if !ok || size <= 0 || total > math.MaxInt64-size {
			_ = s.store.MarkUncertain(ctx, ownerID, sandbox.ID, "database size baseline is invalid")
			return Sandbox{}, errors.New("sandbox database size baseline is invalid")
		}
		total += size
	}
	limit, err := growthLimit(total, s.policy.GrowthPercent)
	if err != nil {
		_ = s.store.MarkUncertain(ctx, ownerID, sandbox.ID, "sample database growth threshold is invalid")
		return Sandbox{}, err
	}
	if err = s.store.ActivateBranch(ctx, ownerID, sandbox.ID, snapshot.Sizes, total, limit); err != nil {
		return Sandbox{}, err
	}
	sandbox.State, sandbox.BranchLogicalBytes = StateActive, snapshot.BranchLogical
	sandbox.SampleDatabaseBytes, sandbox.SampleGrowthLimitBytes, sandbox.DatabaseSizes = total, limit, snapshot.Sizes
	return s.publicMetadata(sandbox), nil
}

func (s *BranchService) cleanupFailedCreate(ownerID string, sandbox Sandbox) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	current, err := s.store.BeginDelete(ctx, ownerID, sandbox.ID)
	if err != nil {
		return err
	}
	if err = s.deleteOwnedBranch(ctx, current); err != nil {
		_ = s.store.RecordCleanupFailure(ctx, ownerID, current.ID, err)
		return err
	}
	return s.store.CompleteDelete(ctx, ownerID, current.ID)
}

func (s *BranchService) waitReady(ctx context.Context, branchID string) (NeonBranch, error) {
	deadline := s.now().Add(s.policy.ProvisionTimeout)
	for {
		branch, err := s.provider.GetBranch(ctx, s.projectID, branchID)
		if err == nil && branch.State == "ready" {
			return branch, nil
		}
		if err != nil && ctx.Err() != nil {
			return NeonBranch{}, ctx.Err()
		}
		if !s.now().Before(deadline) {
			return NeonBranch{}, errors.New("neon child branch did not become ready before timeout")
		}
		select {
		case <-ctx.Done():
			return NeonBranch{}, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (s *BranchService) Get(ctx context.Context, ownerID string) (Sandbox, error) {
	sandbox, err := s.store.LoadOwner(ctx, ownerID)
	if err != nil {
		return Sandbox{}, err
	}
	if sandbox.State != StateActive {
		return Sandbox{}, ErrSandboxGone
	}
	sandbox, err = s.refreshBranchLogicalSize(ctx, ownerID, sandbox)
	if err != nil {
		return Sandbox{}, err
	}
	return s.publicMetadata(sandbox), nil
}

func (s *BranchService) Execute(ctx context.Context, ownerID, database, query string, args []any) (QueryResponse, error) {
	queryCtx, cancel := context.WithTimeout(ctx, QueryTimeout)
	defer cancel()
	if !containsSampleDatabase(database) {
		return QueryResponse{}, errors.New("database is not part of the sample clone")
	}
	sandbox, err := s.store.LoadOwner(queryCtx, ownerID)
	if err != nil {
		return QueryResponse{}, err
	}
	if sandbox.State != StateActive {
		return QueryResponse{}, ErrSandboxGone
	}
	lease, err := s.ids.NewID()
	if err != nil {
		return QueryResponse{}, err
	}
	now := s.now().UTC()
	if err = s.store.BeginQuery(queryCtx, ownerID, sandbox.ID, lease, now, QueryTimeout+QueryLeaseOverhead); err != nil {
		return QueryResponse{}, err
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanupCancel()
		_ = s.store.EndQuery(cleanupCtx, ownerID, sandbox.ID, lease)
	}()
	if err = s.store.Touch(queryCtx, sandbox.ID, now); err != nil {
		return QueryResponse{}, err
	}
	sandbox.LastActivityAt = now
	result, err := s.query.Execute(queryCtx, sandbox, database, query, args)
	if err != nil {
		return QueryResponse{}, err
	}
	// A successful COMMIT is returned directly. GET refreshes the observational
	// branch logical-size metric, so provider latency cannot delay or fail a
	// committed write.
	return result, nil
}

func (s *BranchService) refreshBranchLogicalSize(ctx context.Context, ownerID string, sandbox Sandbox) (Sandbox, error) {
	branch, err := s.provider.GetBranch(ctx, s.projectID, sandbox.BranchID)
	if err != nil {
		return Sandbox{}, errors.New("refresh private Neon branch size")
	}
	if branch.ID != sandbox.BranchID || branch.ProjectID != s.projectID || branch.Name != sandbox.BranchName || branch.State != "ready" {
		return Sandbox{}, errors.New("neon returned invalid private branch size metadata")
	}
	if branch.LogicalSize > 0 && branch.LogicalSize != sandbox.BranchLogicalBytes {
		if err = s.store.PersistBranchResources(ctx, ownerID, sandbox.ID, s.projectID, sandbox.BranchID, sandbox.EndpointID, branch.LogicalSize); err != nil {
			return Sandbox{}, err
		}
		sandbox.BranchLogicalBytes = branch.LogicalSize
	}
	return sandbox, nil
}

func (s *BranchService) Delete(ctx context.Context, ownerID string) error {
	sandbox, err := s.store.LoadOwner(ctx, ownerID)
	if err != nil {
		return err
	}
	sandbox, err = s.store.BeginDelete(ctx, ownerID, sandbox.ID)
	if err != nil {
		return err
	}
	if err = s.deleteOwnedBranch(ctx, sandbox); err != nil {
		_ = s.store.RecordCleanupFailure(ctx, ownerID, sandbox.ID, err)
		return err
	}
	return s.store.CompleteDelete(ctx, ownerID, sandbox.ID)
}

func (s *BranchService) deleteOwnedBranch(ctx context.Context, sandbox Sandbox) error {
	if sandbox.BranchID != "" {
		branch, err := s.provider.GetBranch(ctx, s.projectID, sandbox.BranchID)
		if err != nil {
			if neonBranchIsAbsent(err) {
				return nil
			}
			return errors.New("confirm private Neon branch by ID before deletion")
		}
		if branch.ID != sandbox.BranchID || branch.ProjectID != s.projectID || branch.Name != sandbox.BranchName {
			return errors.New("refusing to delete a Neon branch that does not match its durable ID and name")
		}
		return s.provider.DeleteBranch(ctx, s.projectID, branch.ID)
	}
	branch, found, err := s.provider.FindBranchByName(ctx, s.projectID, sandbox.BranchName)
	if err != nil {
		return errors.New("reconcile private Neon branch before deletion")
	}
	if !found {
		if sandbox.CreatedAt.IsZero() || s.now().UTC().Before(sandbox.CreatedAt.Add(UnknownBranchAbsenceGrace)) {
			return errors.New("private Neon branch absence is not yet confirmed after the create grace period")
		}
		return nil
	}
	if branch.ProjectID != s.projectID || branch.Name != sandbox.BranchName || !validNeonID(branch.ID) || (sandbox.BranchID != "" && branch.ID != sandbox.BranchID) {
		return errors.New("refusing to delete a Neon branch not owned by this sandbox")
	}
	return s.provider.DeleteBranch(ctx, s.projectID, branch.ID)
}

func neonBranchIsAbsent(err error) bool {
	var apiErr *neonAPIError
	return errors.As(err, &apiErr) && apiErr.Status == 404
}

func (s *BranchService) SweepExpired(ctx context.Context, limit int) error {
	now := s.now().UTC()
	expired, err := s.store.Expired(ctx, now.Add(-s.policy.IdleTTL), now.Add(-SandboxInitializationCleanupTTL), limit)
	if err != nil {
		return err
	}
	for _, candidate := range expired {
		current, beginErr := s.store.BeginDelete(ctx, candidate.OwnerUserID, candidate.ID)
		if beginErr != nil {
			continue
		}
		if err = s.deleteOwnedBranch(ctx, current); err != nil {
			_ = s.store.RecordCleanupFailure(ctx, current.OwnerUserID, current.ID, err)
			continue
		}
		if err = s.store.CompleteDelete(ctx, current.OwnerUserID, current.ID); err != nil {
			return err
		}
	}
	return nil
}

func ShouldExpire(candidate Sandbox, idleCutoff, initializationCutoff time.Time) bool {
	switch candidate.State {
	case StateActive:
		return !candidate.LastActivityAt.After(idleCutoff)
	case StatePending, StateUncertain:
		return !candidate.CreatedAt.After(initializationCutoff)
	case StateDeleting:
		return !candidate.CreatedAt.After(initializationCutoff) || !candidate.LastActivityAt.After(idleCutoff)
	default:
		return false
	}
}

func (s *BranchService) publicMetadata(sandbox Sandbox) Sandbox {
	// Provider IDs, endpoint names, credentials, and SQL connection metadata are
	// not returned to callers; the app uses only a routed backend query surface.
	sandbox.BranchName, sandbox.ProjectID, sandbox.BranchID, sandbox.EndpointID = "", "", "", ""
	sandbox.DatabaseSizes = nil
	return sandbox
}

func containsSampleDatabase(value string) bool {
	for _, db := range SampleDatabaseIDs {
		if value == db {
			return true
		}
	}
	return false
}

func growthLimit(sampleBytes int64, percent int) (int64, error) {
	if sampleBytes <= 0 || percent < 0 || percent > 100 {
		return 0, errors.New("invalid sample growth threshold")
	}
	factor := int64(100 + percent)
	if sampleBytes > (math.MaxInt64-99)/factor {
		return 0, errors.New("sample growth threshold overflow")
	}
	base := sampleBytes * factor
	return (base + 99) / 100, nil
}

func (s *BranchService) String() string { return fmt.Sprintf("BranchService{project:%s}", s.projectID) }
