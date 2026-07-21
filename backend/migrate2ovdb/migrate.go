package migrate2ovdb

import (
	"context"
	"fmt"
	"sort"

	dalgo2ghingitdb "github.com/ingitdb/dalgo2ingitdb4github"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"gopkg.in/yaml.v3"
)

// MigrateResult summarizes a Firestore -> GitHub migration.
type MigrateResult struct {
	SpaceID coretypes.SpaceID `json:"spaceID"`
	// RecordsRead is how many records were read from Firestore.
	RecordsRead int `json:"recordsRead"`
	// FilesWritten is how many files were committed to the repo.
	FilesWritten int `json:"filesWritten"`
	// CommitSHA is the SHA of the single commit that applied the migration
	// (empty on a dry run or when there was nothing to write).
	CommitSHA string `json:"commitSHA,omitempty"`
	// Paths lists the repo-relative paths written (sorted, for a stable summary).
	Paths []string `json:"paths"`
}

// MigrateOptions tunes a migration.
type MigrateOptions struct {
	// DryRun reads and encodes but does not commit to GitHub.
	DryRun bool
	// CommitMessage overrides the default commit message.
	CommitMessage string
}

// Migrate reads the whole registered subtree of a space from Firestore (via
// reader) and writes each record into the granted GitHub repo (via access) in a
// single atomic commit. GitHub becomes the source of truth for the migrated
// records (storage mode 3).
//
// TODO(ovdb): this is a full snapshot write, not an incremental sync. Large
// spaces should be chunked and the operation made async (Cloud Tasks delayer)
// — see facade4ovdb for the synchronous-PoC note.
func Migrate(
	ctx context.Context,
	spaceID coretypes.SpaceID,
	reader SpaceReader,
	access *RepoAccess,
	opts MigrateOptions,
) (MigrateResult, error) {
	result := MigrateResult{SpaceID: spaceID}

	if spaceID == "" {
		return result, fmt.Errorf("spaceID is required")
	}

	records, err := reader.ReadSpaceRecords(ctx, spaceID)
	if err != nil {
		return result, fmt.Errorf("failed to read space records: %w", err)
	}
	result.RecordsRead = len(records)

	changes := make([]dalgo2ghingitdb.TreeChange, 0, len(records))
	seen := make(map[string]struct{}, len(records))
	for _, rec := range records {
		content, encErr := yaml.Marshal(rec.Data)
		if encErr != nil {
			return result, fmt.Errorf("failed to encode record %s/%s/%s: %w", rec.Module, rec.Collection, rec.ID, encErr)
		}
		path := rec.RepoPath(spaceID)
		// Two records mapping to the same repo path would silently clobber each
		// other in the tree (last write wins) and desync the mirror. Fail loudly
		// instead of losing a record — the migration is not idempotent otherwise.
		if _, dup := seen[path]; dup {
			return result, fmt.Errorf("duplicate target repo path %q (record %s/%s/%s collides with an earlier record)", path, rec.Module, rec.Collection, rec.ID)
		}
		seen[path] = struct{}{}
		changes = append(changes, dalgo2ghingitdb.TreeChange{Path: path, Content: content})
		result.Paths = append(result.Paths, path)
	}
	sort.Strings(result.Paths)
	result.FilesWritten = len(changes)

	if opts.DryRun || len(changes) == 0 {
		return result, nil
	}

	message := opts.CommitMessage
	if message == "" {
		message = fmt.Sprintf("ovdb: migrate space %s from Firestore (%d records)", spaceID, len(changes))
	}
	sha, err := access.Writer.CommitChanges(ctx, message, changes)
	if err != nil {
		return result, fmt.Errorf("failed to commit migration to GitHub: %w", err)
	}
	result.CommitSHA = sha
	return result, nil
}
