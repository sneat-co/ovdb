package migrate2ovdb

import (
	"context"
	"fmt"
	"reflect"
	"sort"

	"github.com/sneat-co/sneat-go-core/coretypes"
	"gopkg.in/yaml.v3"
)

// Divergence kinds. They are named from the mode-3 rule that GitHub is the
// source of truth and Firestore is the disposable mirror, so RecoveryAction
// describes what would change in FIRESTORE to make it match GitHub.
const (
	// DivergenceMissingInGitHub: the record is in Firestore but not in the repo.
	DivergenceMissingInGitHub = "missing_in_github"
	// DivergenceExtraInGitHub: the record is in the repo but not in Firestore.
	DivergenceExtraInGitHub = "extra_in_github"
	// DivergenceContentDiffers: the record exists in both but the content differs.
	DivergenceContentDiffers = "content_differs"
)

// Recovery actions (dry-run "what would change in Firestore" to rebuild the
// mirror from GitHub, the mode-3 canonical direction).
const (
	RecoveryDeleteFromFirestore = "delete_from_firestore"
	RecoveryCreateInFirestore   = "create_in_firestore"
	RecoveryOverwriteFromGitHub = "overwrite_firestore_from_github"
)

// Divergence is one difference between Firestore and the GitHub repo.
type Divergence struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	// RecoveryAction is what rebuilding Firestore from GitHub (GitHub = source
	// of truth) would do for this path. It is a DRY-RUN description only.
	RecoveryAction string `json:"recoveryAction"`
}

// VerifyResult reports the outcome of comparing Firestore to the GitHub repo.
type VerifyResult struct {
	SpaceID coretypes.SpaceID `json:"spaceID"`
	// FirestoreRecords / GitHubFiles are the counts on each side.
	FirestoreRecords int `json:"firestoreRecords"`
	GitHubFiles      int `json:"githubFiles"`
	// InSync is true when there are no divergences.
	InSync bool `json:"inSync"`
	// Divergences lists every difference (sorted by path).
	Divergences []Divergence `json:"divergences"`
}

// Verify compares the space's Firestore subtree against the granted GitHub repo
// and reports divergences. It is read-only.
//
// The recovery direction is mode-3 canonical: GitHub is the source of truth, so
// each divergence's RecoveryAction is the dry-run of rebuilding Firestore from
// GitHub. Applying those actions (the actual Firestore-rebuild write) is
// deferred — see the TODO below.
//
// TODO(ovdb): wire the actual rebuild-write (apply RecoveryActions to Firestore
// in a transaction) as the next step. Verify deliberately stays read-only for
// this PoC so it is safe to run against production spaces.
func Verify(
	ctx context.Context,
	spaceID coretypes.SpaceID,
	reader SpaceReader,
	access *RepoAccess,
) (VerifyResult, error) {
	result := VerifyResult{SpaceID: spaceID}

	// Firestore side: expected path -> record.
	records, err := reader.ReadSpaceRecords(ctx, spaceID)
	if err != nil {
		return result, fmt.Errorf("failed to read space records: %w", err)
	}
	result.FirestoreRecords = len(records)
	firestoreByPath := make(map[string]SpaceRecord, len(records))
	for _, rec := range records {
		firestoreByPath[rec.RepoPath(spaceID)] = rec
	}

	// GitHub side: every blob under the space directory.
	spaceDir := fmt.Sprintf("spaces/%s", spaceID)
	repoPaths, err := access.Writer.ListFilesUnder(ctx, spaceDir)
	if err != nil {
		return result, fmt.Errorf("failed to list repo files under %s: %w", spaceDir, err)
	}
	githubSet := make(map[string]bool, len(repoPaths))
	for _, p := range repoPaths {
		githubSet[p] = true
	}
	result.GitHubFiles = len(githubSet)

	var divergences []Divergence

	// Firestore -> compare against GitHub.
	for path, rec := range firestoreByPath {
		if !githubSet[path] {
			divergences = append(divergences, Divergence{
				Path:           path,
				Kind:           DivergenceMissingInGitHub,
				RecoveryAction: RecoveryDeleteFromFirestore,
			})
			continue
		}
		same, cmpErr := repoRecordMatches(ctx, access.Reader, path, rec)
		if cmpErr != nil {
			return result, cmpErr
		}
		if !same {
			divergences = append(divergences, Divergence{
				Path:           path,
				Kind:           DivergenceContentDiffers,
				RecoveryAction: RecoveryOverwriteFromGitHub,
			})
		}
	}

	// GitHub files with no Firestore counterpart.
	for _, path := range repoPaths {
		if _, ok := firestoreByPath[path]; !ok {
			divergences = append(divergences, Divergence{
				Path:           path,
				Kind:           DivergenceExtraInGitHub,
				RecoveryAction: RecoveryCreateInFirestore,
			})
		}
	}

	sort.Slice(divergences, func(i, j int) bool {
		if divergences[i].Path == divergences[j].Path {
			return divergences[i].Kind < divergences[j].Kind
		}
		return divergences[i].Path < divergences[j].Path
	})
	result.Divergences = divergences
	result.InSync = len(divergences) == 0
	return result, nil
}

// repoRecordMatches reports whether the repo file at path decodes to the same
// data as the Firestore record. Comparison is semantic (both sides parsed to
// generic maps) so YAML key ordering / formatting differences are not flagged.
func repoRecordMatches(ctx context.Context, reader repoReader, path string, rec SpaceRecord) (bool, error) {
	content, found, err := reader.ReadFile(ctx, path)
	if err != nil {
		return false, fmt.Errorf("failed to read repo file %s: %w", path, err)
	}
	if !found {
		return false, nil
	}
	var repoData map[string]any
	if err = yaml.Unmarshal(content, &repoData); err != nil {
		return false, fmt.Errorf("failed to parse repo file %s as YAML: %w", path, err)
	}
	// Normalize the Firestore side through the same YAML round-trip so both maps
	// have identical dynamic types (yaml decodes into map[string]any with
	// []any / float64 etc.), making DeepEqual reliable.
	normalized, err := yamlRoundTrip(rec.Data)
	if err != nil {
		return false, fmt.Errorf("failed to normalize Firestore record %s: %w", path, err)
	}
	return reflect.DeepEqual(normalized, repoData), nil
}

// yamlRoundTrip marshals then unmarshals data so its dynamic types match what a
// YAML parse of the repo file produces.
func yamlRoundTrip(data map[string]any) (map[string]any, error) {
	encoded, err := yaml.Marshal(data)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err = yaml.Unmarshal(encoded, &out); err != nil {
		return nil, err
	}
	return out, nil
}
