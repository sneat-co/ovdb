package migrate2ovdb

import (
	"context"
	"errors"
	"strings"
	"testing"

	dalgo2ghingitdb "github.com/ingitdb/dalgo2ingitdb4github"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"gopkg.in/yaml.v3"
)

// fakeSpaceReader returns fixed records (or an error).
type fakeSpaceReader struct {
	records []SpaceRecord
	err     error
}

func (f fakeSpaceReader) ReadSpaceRecords(context.Context, coretypes.SpaceID) ([]SpaceRecord, error) {
	return f.records, f.err
}

// fakeRepoWriter records the changes committed and serves ListFilesUnder from a
// preset file set.
type fakeRepoWriter struct {
	committed    []dalgo2ghingitdb.TreeChange
	commitMsg    string
	commitCalled int
	sha          string
	commitErr    error
	files        []string // for ListFilesUnder
	listErr      error
}

func (f *fakeRepoWriter) CommitChanges(_ context.Context, message string, changes []dalgo2ghingitdb.TreeChange) (string, error) {
	f.commitCalled++
	f.commitMsg = message
	f.committed = changes
	if f.commitErr != nil {
		return "", f.commitErr
	}
	if f.sha == "" {
		return "sha-fake", nil
	}
	return f.sha, nil
}

func (f *fakeRepoWriter) ListFilesUnder(_ context.Context, _ string) ([]string, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.files, nil
}

// fakeRepoReader serves files from an in-memory map (path -> content).
type fakeRepoReader struct {
	files map[string][]byte
	err   error
}

func (f fakeRepoReader) ReadFile(_ context.Context, path string) ([]byte, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	content, ok := f.files[path]
	return content, ok, nil
}

func sampleRecords() []SpaceRecord {
	return []SpaceRecord{
		{Module: "contactus", Collection: "contacts", ID: "c1", Data: map[string]any{"name": "Alice"}},
		{Module: "contactus", Collection: "contacts", ID: "c2", Data: map[string]any{"name": "Bob"}},
		{Module: "listus", Collection: "lists", ID: "l1", Data: map[string]any{"title": "Groceries"}},
	}
}

func TestMigrate_CleanMigration(t *testing.T) {
	writer := &fakeRepoWriter{sha: "commit123"}
	access := &RepoAccess{Writer: writer, Reader: fakeRepoReader{}, Branch: "main"}
	reader := fakeSpaceReader{records: sampleRecords()}

	result, err := Migrate(context.Background(), "space1", reader, access, MigrateOptions{})
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if result.RecordsRead != 3 || result.FilesWritten != 3 {
		t.Errorf("expected 3 records/files, got read=%d written=%d", result.RecordsRead, result.FilesWritten)
	}
	if result.CommitSHA != "commit123" {
		t.Errorf("expected commit sha, got %q", result.CommitSHA)
	}
	if writer.commitCalled != 1 {
		t.Errorf("expected exactly one commit, got %d", writer.commitCalled)
	}
	// Verify the expected repo paths were written.
	wantPaths := map[string]bool{
		"spaces/space1/contactus/contacts/c1.yaml": false,
		"spaces/space1/contactus/contacts/c2.yaml": false,
		"spaces/space1/listus/lists/l1.yaml":       false,
	}
	for _, ch := range writer.committed {
		if _, ok := wantPaths[ch.Path]; !ok {
			t.Errorf("unexpected path committed: %s", ch.Path)
			continue
		}
		wantPaths[ch.Path] = true
		// Content must be valid YAML of the record data.
		var got map[string]any
		if err := yaml.Unmarshal(ch.Content, &got); err != nil {
			t.Errorf("committed content for %s is not YAML: %v", ch.Path, err)
		}
	}
	for path, seen := range wantPaths {
		if !seen {
			t.Errorf("expected path %s to be committed", path)
		}
	}
}

func TestMigrate_DryRunDoesNotCommit(t *testing.T) {
	writer := &fakeRepoWriter{}
	access := &RepoAccess{Writer: writer, Reader: fakeRepoReader{}}
	reader := fakeSpaceReader{records: sampleRecords()}

	result, err := Migrate(context.Background(), "space1", reader, access, MigrateOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Migrate dry run: %v", err)
	}
	if writer.commitCalled != 0 {
		t.Errorf("dry run must not commit, got %d commits", writer.commitCalled)
	}
	if result.FilesWritten != 3 {
		t.Errorf("dry run should still report files to write, got %d", result.FilesWritten)
	}
	if result.CommitSHA != "" {
		t.Errorf("dry run must not have a commit sha, got %q", result.CommitSHA)
	}
}

func TestMigrate_EmptySpaceNoCommit(t *testing.T) {
	writer := &fakeRepoWriter{}
	access := &RepoAccess{Writer: writer, Reader: fakeRepoReader{}}
	reader := fakeSpaceReader{records: nil}

	result, err := Migrate(context.Background(), "space1", reader, access, MigrateOptions{})
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if writer.commitCalled != 0 {
		t.Errorf("empty space must not commit, got %d", writer.commitCalled)
	}
	if result.FilesWritten != 0 {
		t.Errorf("expected 0 files, got %d", result.FilesWritten)
	}
}

func TestMigrate_ReadError(t *testing.T) {
	access := &RepoAccess{Writer: &fakeRepoWriter{}, Reader: fakeRepoReader{}}
	reader := fakeSpaceReader{err: errors.New("boom")}
	_, err := Migrate(context.Background(), "space1", reader, access, MigrateOptions{})
	if err == nil {
		t.Fatal("expected error from reader")
	}
}

func TestMigrate_CommitError(t *testing.T) {
	writer := &fakeRepoWriter{commitErr: errors.New("github down")}
	access := &RepoAccess{Writer: writer, Reader: fakeRepoReader{}}
	reader := fakeSpaceReader{records: sampleRecords()}
	_, err := Migrate(context.Background(), "space1", reader, access, MigrateOptions{})
	if err == nil {
		t.Fatal("expected commit error")
	}
}

func TestMigrate_DuplicatePathFailsLoudly(t *testing.T) {
	// Two records that map to the same repo path (same module/collection/id) would
	// silently clobber each other in the tree — the migration must fail instead.
	writer := &fakeRepoWriter{}
	access := &RepoAccess{Writer: writer, Reader: fakeRepoReader{}}
	reader := fakeSpaceReader{records: []SpaceRecord{
		{Module: "contactus", Collection: "contacts", ID: "dup", Data: map[string]any{"name": "A"}},
		{Module: "contactus", Collection: "contacts", ID: "dup", Data: map[string]any{"name": "B"}},
	}}
	_, err := Migrate(context.Background(), "space1", reader, access, MigrateOptions{})
	if err == nil {
		t.Fatal("expected an error for duplicate target repo path")
	}
	if !strings.Contains(err.Error(), "duplicate target repo path") {
		t.Errorf("unexpected error: %v", err)
	}
	if writer.commitCalled != 0 {
		t.Errorf("must not commit when a collision is detected, got %d commits", writer.commitCalled)
	}
}

func TestMigrate_EmptySpaceIDFails(t *testing.T) {
	writer := &fakeRepoWriter{}
	access := &RepoAccess{Writer: writer, Reader: fakeRepoReader{}}
	reader := fakeSpaceReader{records: sampleRecords()}
	if _, err := Migrate(context.Background(), "", reader, access, MigrateOptions{}); err == nil {
		t.Fatal("expected an error for an empty spaceID")
	}
	if writer.commitCalled != 0 {
		t.Errorf("must not commit for empty spaceID, got %d commits", writer.commitCalled)
	}
}
