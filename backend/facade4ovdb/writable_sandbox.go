package facade4ovdb

import (
	"context"
	"errors"
	"time"

	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
	"github.com/sneat-co/sneat-core-modules/userus/dbo4userus"
	"github.com/sneat-co/sneat-go-core/facade"
)

// WritableSandboxConfig is populated only by the trusted host runtime. The
// Neon API key and owner role never enter request or response DTOs.
type WritableSandboxConfig struct {
	Enabled               bool
	NeonAPIKey            string
	NeonProjectID         string
	NeonSourceBranchID    string
	NeonAdminRole         string
	NeonWriterPasswordKey string
}

type WritableSandboxInfo struct {
	Databases              []string  `json:"databases"`
	CreatedAt              time.Time `json:"createdAt"`
	LastActivityAt         time.Time `json:"lastActivityAt"`
	IdleExpiresAt          time.Time `json:"idleExpiresAt"`
	SampleDatabaseBytes    int64     `json:"sampleDatabaseBytes"`
	SampleGrowthLimitBytes int64     `json:"sampleGrowthLimitBytes"`
	BranchLogicalBytes     int64     `json:"branchLogicalBytes"`
}

type WritableSandbox interface {
	Create(context.Context, string, string) (WritableSandboxInfo, error)
	Get(context.Context, string) (WritableSandboxInfo, error)
	Delete(context.Context, string) error
	Execute(context.Context, string, string, string, []any) (sandbox4ovdb.QueryResponse, error)
	SweepExpired(context.Context, int) error
}

var ErrRegisteredSandboxUserRequired = errors.New("registered user profile is required")

type writableSandboxAdapter struct{ service *sandbox4ovdb.BranchService }

func NewConfiguredWritableSandbox(ctx context.Context, c WritableSandboxConfig) (WritableSandbox, error) {
	if !c.Enabled {
		return nil, errors.New("writable PostgreSQL demo sandboxes are disabled")
	}
	if c.NeonAdminRole == "" || len(c.NeonWriterPasswordKey) < 32 {
		return nil, errors.New("neon sandbox admin role and writer password key are required")
	}
	db, err := facade.GetSneatDB(ctx)
	if err != nil {
		return nil, err
	}
	store, err := dal4ovdb.NewSandboxStore(db)
	if err != nil {
		return nil, err
	}
	provider, err := sandbox4ovdb.NewNeonClient(sandbox4ovdb.NeonConfig{APIKey: c.NeonAPIKey})
	if err != nil {
		return nil, err
	}
	postgres := sandbox4ovdb.BranchPostgres{Provider: provider, AdminRole: c.NeonAdminRole, WriterPasswordKey: []byte(c.NeonWriterPasswordKey)}
	service, err := sandbox4ovdb.NewBranchService(sandbox4ovdb.BranchServiceConfig{
		Store: store, Provider: provider, Bootstrap: postgres, Query: postgres,
		SourceProjectID: c.NeonProjectID, SourceBranchID: c.NeonSourceBranchID, Policy: sandbox4ovdb.DefaultPolicy(),
	})
	if err != nil {
		return nil, err
	}
	return &writableSandboxAdapter{service: service}, nil
}

func (a *writableSandboxAdapter) Create(ctx context.Context, owner, requestID string) (WritableSandboxInfo, error) {
	if err := requireRegisteredSandboxOwner(ctx, owner); err != nil {
		return WritableSandboxInfo{}, err
	}
	s, err := a.service.Create(ctx, owner, "", requestID)
	return sandboxInfo(s), err
}
func (a *writableSandboxAdapter) Get(ctx context.Context, owner string) (WritableSandboxInfo, error) {
	if err := requireRegisteredSandboxOwner(ctx, owner); err != nil {
		return WritableSandboxInfo{}, err
	}
	s, err := a.service.Get(ctx, owner)
	return sandboxInfo(s), err
}
func (a *writableSandboxAdapter) Delete(ctx context.Context, owner string) error {
	if err := requireRegisteredSandboxOwner(ctx, owner); err != nil {
		return err
	}
	return a.service.Delete(ctx, owner)
}
func (a *writableSandboxAdapter) Execute(ctx context.Context, owner, database, query string, args []any) (sandbox4ovdb.QueryResponse, error) {
	if err := requireRegisteredSandboxOwner(ctx, owner); err != nil {
		return sandbox4ovdb.QueryResponse{}, err
	}
	return a.service.Execute(ctx, owner, database, query, args)
}
func (a *writableSandboxAdapter) SweepExpired(ctx context.Context, limit int) error {
	return a.service.SweepExpired(ctx, limit)
}

func requireRegisteredSandboxOwner(ctx context.Context, owner string) error {
	identity, ok := ctx.(facade.ContextWithUser)
	if owner == "" || !ok || identity.User() == nil || identity.User().GetUserID() != owner {
		return ErrRegisteredSandboxUserRequired
	}
	db, err := facade.GetSneatDB(ctx)
	if err != nil {
		return err
	}
	user := dbo4userus.NewUserEntry(owner)
	if err = db.Get(ctx, user.Record); err != nil {
		if record.IsNotFound(err) {
			return ErrRegisteredSandboxUserRequired
		}
		return err
	}
	if user.Data == nil || user.Data.IsAnonymous {
		return ErrRegisteredSandboxUserRequired
	}
	return nil
}

func sandboxInfo(s sandbox4ovdb.Sandbox) WritableSandboxInfo {
	return WritableSandboxInfo{Databases: append([]string(nil), sandbox4ovdb.SampleDatabaseIDs...), CreatedAt: s.CreatedAt, LastActivityAt: s.LastActivityAt, IdleExpiresAt: s.LastActivityAt.Add(sandbox4ovdb.DefaultInactiveLifetime), SampleDatabaseBytes: s.SampleDatabaseBytes, SampleGrowthLimitBytes: s.SampleGrowthLimitBytes, BranchLogicalBytes: s.BranchLogicalBytes}
}
