package facade4ovdb

import (
	"context"
	"fmt"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
	"net/http"
	"sync"
)

type StartGitHubExportRequest struct {
	dto4spaceus.SpaceRequest
	IdempotencyKey string `json:"idempotencyKey"`
}
type StatusGitHubExportRequest struct {
	dto4spaceus.SpaceRequest
	ExportID string `json:"exportID,omitempty"`
}
type GitHubExportResponse struct {
	Export *export4ovdb.Receipt `json:"export"`
}

var newGitHubExportService = defaultGitHubExportService
var snapshotReaderMu sync.RWMutex
var completeSnapshotReader export4ovdb.SnapshotReader

// ConfigureCompleteSpaceSnapshotReader installs the host's recursive Firestore adapter.
func ConfigureCompleteSpaceSnapshotReader(reader export4ovdb.SnapshotReader) {
	snapshotReaderMu.Lock()
	completeSnapshotReader = reader
	snapshotReaderMu.Unlock()
}

func StartGitHubExport(ctx facade.ContextWithUser, r StartGitHubExportRequest) (GitHubExportResponse, error) {
	if err := r.Validate(); err != nil {
		return GitHubExportResponse{}, err
	}
	if ctx.User().GetUserID() == "" {
		return GitHubExportResponse{}, fmt.Errorf("%w: no current user", facade.ErrUnauthorized)
	}
	if err := requireSpaceAdmin(ctx, r.SpaceRequest, ctx.User().GetUserID()); err != nil {
		return GitHubExportResponse{}, err
	}
	s, err := newGitHubExportService(ctx)
	if err != nil {
		return GitHubExportResponse{}, err
	}
	c, err := getConnectionForSpace(ctx, string(r.SpaceID))
	if err != nil {
		return GitHubExportResponse{}, err
	}
	x, err := s.Start(ctx, export4ovdb.Request{ApplicationID: SneatAppApplicationID, ConnectionID: c.ID, SpaceID: string(r.SpaceID), IdempotencyKey: r.IdempotencyKey})
	return GitHubExportResponse{Export: x}, err
}
func RefreshGitHubExport(ctx facade.ContextWithUser, r StatusGitHubExportRequest) (GitHubExportResponse, error) {
	if err := r.Validate(); err != nil {
		return GitHubExportResponse{}, err
	}
	if ctx.User().GetUserID() == "" {
		return GitHubExportResponse{}, fmt.Errorf("%w: no current user", facade.ErrUnauthorized)
	}
	if err := requireSpaceAdmin(ctx, r.SpaceRequest, ctx.User().GetUserID()); err != nil {
		return GitHubExportResponse{}, err
	}
	s, err := newGitHubExportService(ctx)
	if err != nil {
		return GitHubExportResponse{}, err
	}
	c, err := getConnectionForSpace(ctx, string(r.SpaceID))
	if err != nil {
		return GitHubExportResponse{}, err
	}
	x, err := s.Refresh(ctx, export4ovdb.Request{ApplicationID: SneatAppApplicationID, ConnectionID: c.ID, SpaceID: string(r.SpaceID)}, r.ExportID)
	return GitHubExportResponse{Export: x}, err
}
func getConnectionForSpace(ctx context.Context, spaceID string) (*connection4ovdb.Connection, error) {
	db, err := facade.GetSneatDB(ctx)
	if err != nil {
		return nil, err
	}
	s, err := dal4ovdb.NewConnectionStore(db)
	if err != nil {
		return nil, err
	}
	return s.GetConnectionForSpace(ctx, SneatAppApplicationID, spaceID)
}
func defaultGitHubExportService(ctx context.Context) (*export4ovdb.Service, error) {
	db, err := facade.GetSneatDB(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := dal4ovdb.NewConnectionStore(db)
	if err != nil {
		return nil, err
	}
	es, err := dal4ovdb.NewExportStore(db)
	if err != nil {
		return nil, err
	}
	minter, err := token4ovdb.NewMinterFromEnv()
	if err != nil {
		return nil, err
	}
	provider, err := export4ovdb.NewGitHubProvider(func(ctx context.Context, id int64, repo string, permissions map[string]string) (string, error) {
		return minter.InstallationTokenForPermissions(ctx, id, repo, token4ovdb.InstallationPermissions(permissions))
	}, http.DefaultClient, "")
	if err != nil {
		return nil, err
	}
	snapshotReaderMu.RLock()
	reader := completeSnapshotReader
	snapshotReaderMu.RUnlock()
	return &export4ovdb.Service{Connections: cs, Store: es, Reader: reader, Provider: provider}, nil
}
