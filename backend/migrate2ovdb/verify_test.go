package migrate2ovdb

import (
	"context"
	"testing"

	"github.com/sneat-co/sneat-go-core/coretypes"
	"gopkg.in/yaml.v3"
)

// buildRepoFromRecords produces the repo file set (paths + YAML content) that a
// clean migration of these records would have written.
func buildRepoFromRecords(t *testing.T, spaceID coretypes.SpaceID, records []SpaceRecord) (map[string][]byte, []string) {
	t.Helper()
	files := make(map[string][]byte)
	var paths []string
	for _, rec := range records {
		content, err := yaml.Marshal(rec.Data)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		p := rec.RepoPath(spaceID)
		files[p] = content
		paths = append(paths, p)
	}
	return files, paths
}

func newAccess(files map[string][]byte, paths []string) *RepoAccess {
	return &RepoAccess{
		Writer: &fakeRepoWriter{files: paths},
		Reader: fakeRepoReader{files: files},
	}
}

func TestVerify_InSync(t *testing.T) {
	records := sampleRecords()
	files, paths := buildRepoFromRecords(t, "space1", records)
	access := newAccess(files, paths)

	result, err := Verify(context.Background(), "space1", fakeSpaceReader{records: records}, access)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !result.InSync {
		t.Errorf("expected in sync, got divergences: %+v", result.Divergences)
	}
	if result.FirestoreRecords != 3 || result.GitHubFiles != 3 {
		t.Errorf("unexpected counts: fs=%d gh=%d", result.FirestoreRecords, result.GitHubFiles)
	}
}

func TestVerify_MissingInGitHub(t *testing.T) {
	records := sampleRecords()
	// Repo is missing the third record.
	files, paths := buildRepoFromRecords(t, "space1", records[:2])
	access := newAccess(files, paths)

	result, err := Verify(context.Background(), "space1", fakeSpaceReader{records: records}, access)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if result.InSync {
		t.Fatal("expected divergence")
	}
	if len(result.Divergences) != 1 {
		t.Fatalf("expected 1 divergence, got %d: %+v", len(result.Divergences), result.Divergences)
	}
	d := result.Divergences[0]
	if d.Kind != DivergenceMissingInGitHub || d.Path != "spaces/space1/listus/lists/l1.yaml" {
		t.Errorf("unexpected divergence: %+v", d)
	}
	if d.RecoveryAction != RecoveryDeleteFromFirestore {
		t.Errorf("expected recovery %s, got %s", RecoveryDeleteFromFirestore, d.RecoveryAction)
	}
}

func TestVerify_ExtraInGitHub(t *testing.T) {
	records := sampleRecords()
	// Repo has an additional file Firestore does not.
	files, paths := buildRepoFromRecords(t, "space1", records)
	extraPath := "spaces/space1/contactus/contacts/c9.yaml"
	files[extraPath] = []byte("name: Ghost\n")
	paths = append(paths, extraPath)
	access := newAccess(files, paths)

	result, err := Verify(context.Background(), "space1", fakeSpaceReader{records: records}, access)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(result.Divergences) != 1 {
		t.Fatalf("expected 1 divergence, got %d: %+v", len(result.Divergences), result.Divergences)
	}
	d := result.Divergences[0]
	if d.Kind != DivergenceExtraInGitHub || d.Path != extraPath {
		t.Errorf("unexpected divergence: %+v", d)
	}
	if d.RecoveryAction != RecoveryCreateInFirestore {
		t.Errorf("expected recovery %s, got %s", RecoveryCreateInFirestore, d.RecoveryAction)
	}
}

func TestVerify_ContentDiffers(t *testing.T) {
	records := sampleRecords()
	files, paths := buildRepoFromRecords(t, "space1", records)
	// Corrupt the content of one repo file so it diverges from Firestore.
	files["spaces/space1/contactus/contacts/c1.yaml"] = []byte("name: Mallory\n")
	access := newAccess(files, paths)

	result, err := Verify(context.Background(), "space1", fakeSpaceReader{records: records}, access)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(result.Divergences) != 1 {
		t.Fatalf("expected 1 divergence, got %d: %+v", len(result.Divergences), result.Divergences)
	}
	d := result.Divergences[0]
	if d.Kind != DivergenceContentDiffers || d.Path != "spaces/space1/contactus/contacts/c1.yaml" {
		t.Errorf("unexpected divergence: %+v", d)
	}
	if d.RecoveryAction != RecoveryOverwriteFromGitHub {
		t.Errorf("expected recovery %s, got %s", RecoveryOverwriteFromGitHub, d.RecoveryAction)
	}
}

func TestVerify_IgnoresYAMLFormattingDifferences(t *testing.T) {
	records := []SpaceRecord{
		{Module: "contactus", Collection: "contacts", ID: "c1", Data: map[string]any{"name": "Alice", "age": 30}},
	}
	_, paths := buildRepoFromRecords(t, "space1", records)
	// Same data, different key order / spacing — must NOT be flagged.
	files := map[string][]byte{
		"spaces/space1/contactus/contacts/c1.yaml": []byte("age: 30\nname: Alice\n"),
	}
	access := newAccess(files, paths)

	result, err := Verify(context.Background(), "space1", fakeSpaceReader{records: records}, access)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !result.InSync {
		t.Errorf("semantic-equal records must be in sync, got: %+v", result.Divergences)
	}
}
