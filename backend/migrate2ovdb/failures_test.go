package migrate2ovdb

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/internal/faultdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

var errDown = errors.New("github is down")

// unencodable is a value that has no YAML form.
type unencodable struct{}

func (unencodable) MarshalYAML() (any, error) { return nil, errDown }

func TestFirestoreSpaceReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	custom := []CollectionRef{{Module: "trackus", Collection: "trackers"}}
	stored := []struct {
		space, module, collection, id string
	}{
		{"space1", "contactus", "contacts", "c1"},
		{"space1", "listus", "lists", "l1"},
		{"space1", "trackus", "trackers", "t1"}, // not in the default registry
		{"space2", "contactus", "contacts", "c2"},
	}
	db := sneatcoretesting.NewInMemoryTestDB()
	if err := db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		for _, s := range stored {
			key := record.NewKeyWithParentAndID(dbo4spaceus.NewSpaceModuleKey(coretypes.SpaceID(s.space), coretypes.ExtID(s.module)), s.collection, s.id)
			if err := tx.Set(ctx, record.NewRecordWithData(key, &map[string]any{"title": s.id})); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		registry []CollectionRef
		want     []SpaceRecord
	}{
		"default registry": {nil, []SpaceRecord{
			{Module: "contactus", Collection: "contacts", ID: "c1", Data: map[string]any{"title": "c1"}},
			{Module: "listus", Collection: "lists", ID: "l1", Data: map[string]any{"title": "l1"}},
		}},
		"own registry": {custom, []SpaceRecord{{Module: "trackus", Collection: "trackers", ID: "t1", Data: map[string]any{"title": "t1"}}}},
	} {
		got, err := NewFirestoreSpaceReader(db, tc.registry).ReadSpaceRecords(ctx, "space1")
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, tc.want)
		}
	}
	if err := faultdb.Sweep(func() (dal.DB, func(dal.DB) error) {
		return db, func(db dal.DB) error {
			_, err := NewFirestoreSpaceReader(db, nil).ReadSpaceRecords(ctx, "space1")
			return err
		}
	}); err != nil {
		t.Error(err)
	}
}

func TestModuleDocumentPath(t *testing.T) {
	t.Parallel()
	if got := (SpaceRecord{Module: "contactus", ID: "contactus"}).RepoPath("space1"); got != "spaces/space1/contactus.yaml" {
		t.Errorf("path = %s", got)
	}
}

func TestNewRepoAccessNeedsAnOwnerAndARepository(t *testing.T) {
	t.Parallel()
	if access, err := NewRepoAccessFromGrant(&dbo4ovdb.GitHubGrantDbo{Repo: "no-owner", Branch: "main"}, staticTokenProvider("t")); err == nil {
		t.Errorf("access = %+v", access)
	}
}

func TestMigrateReportsRecordsThatCannotBeEncoded(t *testing.T) {
	t.Parallel()
	writer := &fakeRepoWriter{}
	records := []SpaceRecord{{Module: "listus", Collection: "lists", ID: "l1", Data: map[string]any{"x": unencodable{}}}}
	_, err := Migrate(context.Background(), "space1", fakeSpaceReader{records: records}, &RepoAccess{Writer: writer}, MigrateOptions{})
	if !errors.Is(err, errDown) || !strings.Contains(err.Error(), "listus/lists/l1") || writer.commitCalled != 0 {
		t.Errorf("error = %v, commits = %d", err, writer.commitCalled)
	}
}

func TestVerifyFailures(t *testing.T) {
	t.Parallel()
	const path = "spaces/space1/listus/lists/l1.yaml"
	rec := SpaceRecord{Module: "listus", Collection: "lists", ID: "l1", Data: map[string]any{"title": "Groceries"}}
	for name, tc := range map[string]struct {
		reader fakeSpaceReader
		data   any
		access RepoAccess
		want   string
	}{
		"space":         {reader: fakeSpaceReader{err: errDown}, want: "failed to read space records"},
		"file list":     {access: RepoAccess{Writer: &fakeRepoWriter{listErr: errDown}}, want: "failed to list repo files"},
		"file":          {access: RepoAccess{Reader: fakeRepoReader{err: errDown}}, want: "failed to read repo file " + path},
		"file contents": {access: RepoAccess{Reader: fakeRepoReader{files: map[string][]byte{path: []byte("\t")}}}, want: "failed to parse repo file " + path},
		"record":        {data: unencodable{}, access: RepoAccess{Reader: fakeRepoReader{files: map[string][]byte{path: []byte("title: x")}}}, want: "failed to normalize Firestore record " + path},
	} {
		if tc.reader.err == nil {
			tc.reader.records = []SpaceRecord{rec}
			if tc.data != nil {
				tc.reader.records[0].Data = map[string]any{"x": tc.data}
			}
		}
		if tc.access.Writer == nil {
			tc.access.Writer = &fakeRepoWriter{files: []string{path}}
		}
		result, err := Verify(context.Background(), "space1", tc.reader, &tc.access)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) || result.InSync {
			t.Errorf("%s: %+v, %v", name, result, err)
		}
	}
}

func TestVerifyTreatsAFileDeletedMeanwhileAsDifferent(t *testing.T) {
	t.Parallel()
	const path = "spaces/space1/listus/lists/l1.yaml"
	access := &RepoAccess{Writer: &fakeRepoWriter{files: []string{path}}, Reader: fakeRepoReader{}}
	reader := fakeSpaceReader{records: []SpaceRecord{{Module: "listus", Collection: "lists", ID: "l1"}}}
	result, err := Verify(context.Background(), "space1", reader, access)
	if err != nil || result.InSync || result.Divergences[0].Kind != DivergenceContentDiffers {
		t.Errorf("result = %+v, %v", result, err)
	}
}

func TestVerifySortsDivergencesByPath(t *testing.T) {
	t.Parallel()
	access := &RepoAccess{Writer: &fakeRepoWriter{files: []string{"spaces/space1/z.yaml", "spaces/space1/a.yaml"}}, Reader: fakeRepoReader{}}
	result, err := Verify(context.Background(), "space1", fakeSpaceReader{records: sampleRecords()}, access)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, d := range result.Divergences {
		paths = append(paths, d.Path)
	}
	want := []string{
		"spaces/space1/a.yaml", "spaces/space1/contactus/contacts/c1.yaml", "spaces/space1/contactus/contacts/c2.yaml",
		"spaces/space1/listus/lists/l1.yaml", "spaces/space1/z.yaml",
	}
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("paths = %v, want %v", paths, want)
	}
}
