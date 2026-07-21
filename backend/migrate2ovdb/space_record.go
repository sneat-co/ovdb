// Package migrate2ovdb implements the OVDB storage-mode-3 foundation: migrating
// a space's Firestore data into the user's granted GitHub repository (inGitDB)
// and verifying that the two stay in sync.
//
// It is the "migration/reconciler" removal criterion tracked in
// backstage/docs/roadmaps/space-storage-strategy.md. Per that doc GitHub is the
// source of truth in mode 3 and Firestore is a disposable, rebuildable mirror;
// on divergence the canonical-recovery direction is "rebuild Firestore from
// GitHub".
//
// This is PoC-grade: the write path (Firestore -> GitHub) and a read-only verify
// are implemented and strongly tested; the automatic Firestore-rebuild write is
// reported as a dry-run and deferred (see verify.go TODOs).
package migrate2ovdb

import (
	"fmt"

	"github.com/sneat-co/sneat-go-core/coretypes"
)

// SpaceRecord is one migratable record read from a space's Firestore subtree.
// Data is the record content as a generic map so the engine stays independent
// of every module's concrete DBO type (a space's data spans contactus,
// calendarius, assetus, listus, ...).
type SpaceRecord struct {
	// Module is the extension/module ID the record belongs to (e.g. "contactus").
	Module coretypes.ExtID
	// Collection is the sub-collection under the module (e.g. "contacts"),
	// or empty for the module's own document.
	Collection string
	// ID is the record ID within the collection (or the module ID for a module doc).
	ID string
	// Data is the record content.
	Data map[string]any
}

// RepoPath returns the repo-relative path this record maps to in the GitHub
// inGitDB layout. The convention mirrors the format pinned by the
// dalgo2ingitdb golden-fixture contract (nested keys nest under the parent):
//
//	module doc:   spaces/{spaceID}/{module}.yaml
//	module item:  spaces/{spaceID}/{module}/{collection}/{id}.yaml
//
// TODO(ovdb): once mode-3 dual-write wiring firms up, align this exactly with
// the ingitdb.Definition schema of the target repo (this is the single place to
// change the on-disk layout).
func (r SpaceRecord) RepoPath(spaceID coretypes.SpaceID) string {
	if r.Collection == "" {
		return fmt.Sprintf("spaces/%s/%s.yaml", spaceID, r.Module)
	}
	return fmt.Sprintf("spaces/%s/%s/%s/%s.yaml", spaceID, r.Module, r.Collection, r.ID)
}
