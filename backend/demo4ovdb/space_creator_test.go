package demo4ovdb

import (
	"context"
	"testing"

	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

func TestSpaceFacadeCreatorRejectsIdentityWithoutPlatformProfile(t *testing.T) {
	ctx := facade.WithSneatDB(context.Background(), sneatcoretesting.NewInMemoryTestDB())
	if _, err := (SpaceFacadeCreator{}).EnsureDemoSpace(ctx, "firebase-only-user", "ovdb-demo-sneat-space"); err == nil {
		t.Fatal("Firebase/device identity without users/{uid} profile created a Space")
	}
}
