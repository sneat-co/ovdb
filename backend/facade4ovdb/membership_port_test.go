// Copyright 2026 Sneat
package facade4ovdb

import (
	"context"
	"testing"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

type testSpaceMembershipResolver struct{}

func (testSpaceMembershipResolver) IsSpaceAdmin(_ context.Context, _ dal.ReadSession, _ coretypes.SpaceID, userID string) (bool, error) {
	return userID == adminUserID, nil
}

func (testSpaceMembershipResolver) IsSpaceMember(_ context.Context, _ dal.ReadSession, _ coretypes.SpaceID, userID string) (bool, error) {
	return userID == adminUserID || userID == plainUserID, nil
}

func mockSpaceMembershipResolver(t *testing.T) {
	t.Helper()
	original := spaceMembershipResolver
	t.Cleanup(func() { spaceMembershipResolver = original })
	ConfigureSpaceMembershipResolver(testSpaceMembershipResolver{})
}
