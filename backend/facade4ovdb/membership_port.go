// Copyright 2026 Sneat
package facade4ovdb

import (
	"context"
	"fmt"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

// SpaceMembershipResolver is OVDB's narrow dependency on space membership.
// The executable composition supplies its concrete Contactus-backed binding.
type SpaceMembershipResolver interface {
	IsSpaceAdmin(context.Context, dal.ReadSession, coretypes.SpaceID, string) (bool, error)
	IsSpaceMember(context.Context, dal.ReadSession, coretypes.SpaceID, string) (bool, error)
}

var spaceMembershipResolver SpaceMembershipResolver

// ConfigureSpaceMembershipResolver binds OVDB to the host membership model.
func ConfigureSpaceMembershipResolver(resolver SpaceMembershipResolver) {
	spaceMembershipResolver = resolver
}

func isSpaceAdmin(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error) {
	if spaceMembershipResolver == nil {
		return false, fmt.Errorf("OVDB space membership resolver is not configured")
	}
	return spaceMembershipResolver.IsSpaceAdmin(ctx, tx, spaceID, userID)
}

func isSpaceMember(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error) {
	if spaceMembershipResolver == nil {
		return false, fmt.Errorf("OVDB space membership resolver is not configured")
	}
	return spaceMembershipResolver.IsSpaceMember(ctx, tx, spaceID, userID)
}
