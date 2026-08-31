package facade4ovdb

import (
	"context"
	"testing"

	"github.com/sneat-co/ovdb/backend/export4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
)

type contractSnapshotReader struct{}

func (contractSnapshotReader) ReadCompleteSpaceSnapshot(_ context.Context, _ string) (export4ovdb.Snapshot, error) {
	return export4ovdb.Snapshot{}, nil
}

func TestGitHubExportRequestValidationAndReaderConfiguration(t *testing.T) {
	if err := (StartGitHubExportRequest{}).Validate(); err == nil {
		t.Fatal("expected missing Space and idempotency key rejection")
	}
	valid := StartGitHubExportRequest{SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID}, IdempotencyKey: "key"}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (StatusGitHubExportRequest{}).Validate(); err == nil {
		t.Fatal("expected missing Space rejection")
	}
	if err := (StatusGitHubExportRequest{SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID}}).Validate(); err != nil {
		t.Fatal(err)
	}
	ConfigureCompleteSpaceSnapshotReader(contractSnapshotReader{})
	defer ConfigureCompleteSpaceSnapshotReader(nil)
	if _, ok := completeSnapshotReader.(contractSnapshotReader); !ok {
		t.Fatal("configured snapshot reader was not retained")
	}
}
