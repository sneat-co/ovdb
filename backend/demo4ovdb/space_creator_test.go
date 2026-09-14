package demo4ovdb

import (
	"context"
	"testing"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/sneat-co/sneat-go-core/facade"
)

func TestSpaceFacadeCreatorRejectsIdentityWithoutPlatformProfile(t *testing.T) {
	ctx := facade.WithSneatDB(context.Background(), dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	if _, err := (SpaceFacadeCreator{}).EnsureDemoSpace(ctx, "firebase-only-user", "ovdb-demo-sneat-space"); err == nil {
		t.Fatal("Firebase/device identity without users/{uid} profile created a Space")
	}
}
