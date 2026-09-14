package demo4ovdb

import (
	"context"
	"fmt"

	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-core-modules/spaceus/facade4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

// SpaceFacadeCreator calls the existing transactional Space facade. The
// stable request ID makes retries return the same owner-linked group Space.
type SpaceFacadeCreator struct{}

func (SpaceFacadeCreator) EnsureDemoSpace(ctx context.Context, ownerUserID, requestID string) (string, error) {
	result, err := facade4spaceus.CreateSpace(facade.NewContextWithUserID(ctx, ownerUserID), dto4spaceus.CreateSpaceRequest{Type: coretypes.SpaceTypeGroup, Title: SpaceTitle, RequestID: requestID})
	if err != nil {
		return "", fmt.Errorf("create OVDB demo Space: %w", err)
	}
	if result.Space.ID == "" {
		return "", fmt.Errorf("create OVDB demo Space returned no Space ID")
	}
	return string(result.Space.ID), nil
}
