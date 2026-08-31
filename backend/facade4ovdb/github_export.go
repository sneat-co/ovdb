package facade4ovdb

import (
	"context"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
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

func StartGitHubExport(ctx facade.ContextWithUser, r StartGitHubExportRequest) (GitHubExportResponse, error) {
	if err := r.SpaceRequest.Validate(); err != nil {
		return GitHubExportResponse{}, err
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
	if err := r.SpaceRequest.Validate(); err != nil {
		return GitHubExportResponse{}, err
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
	x, err := s.Refresh(ctx, export4ovdb.Request{ApplicationID: SneatAppApplicationID, ConnectionID: c.ID, SpaceID: string(r.SpaceID), IdempotencyKey: r.ExportID}, r.ExportID)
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
	return &export4ovdb.Service{Connections: cs, Store: es}, nil
}
