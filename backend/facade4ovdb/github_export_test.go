package facade4ovdb

import (
	"errors"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
	"testing"
)

func TestGitHubExportFacadeValidationAndUnauthenticated(t *testing.T) {
	if _, err := StartGitHubExport(unauthenticatedContext(), StartGitHubExportRequest{}); err == nil {
		t.Fatal("expected validation")
	}
	r := StartGitHubExportRequest{SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: "s"}, IdempotencyKey: "k"}
	if _, err := StartGitHubExport(unauthenticatedContext(), r); !errors.Is(err, facade.ErrUnauthorized) {
		t.Fatalf("start auth=%v", err)
	}
	if _, err := RefreshGitHubExport(unauthenticatedContext(), StatusGitHubExportRequest{SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: "s"}}); !errors.Is(err, facade.ErrUnauthorized) {
		t.Fatalf("status auth=%v", err)
	}
}
