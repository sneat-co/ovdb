package migrate2ovdb

import (
	"context"
	"fmt"
	"reflect"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

// SpaceReader reads the migratable records of a space. It is the seam that keeps
// the migration/verify engines independent of the storage backend, so tests can
// inject a fake and the real implementation reads Firestore.
type SpaceReader interface {
	ReadSpaceRecords(ctx context.Context, spaceID coretypes.SpaceID) ([]SpaceRecord, error)
}

// CollectionRef names one Firestore sub-collection under a space module that
// holds migratable records, e.g. {Module: "contactus", Collection: "contacts"}.
type CollectionRef struct {
	Module     coretypes.ExtID
	Collection string
}

// DefaultCollectionRegistry is the documented, extensible starter set of space
// sub-collections the migration walks. It intentionally covers the modules the
// OVDB MVP names (contactus / calendarius / assetus / listus).
//
// TODO(ovdb): dalgo has no generic "list sub-collections" primitive and each
// module owns its own layout, so this registry must be extended as modules are
// on-boarded to OVDB (that is why it is a package var, not a hard-coded list).
// The next step is to source it from each module's own extension metadata
// instead of maintaining it here.
var DefaultCollectionRegistry = []CollectionRef{
	{Module: "contactus", Collection: "contacts"},
	{Module: "calendarius", Collection: "happenings"},
	{Module: "assetus", Collection: "assets"},
	{Module: "listus", Collection: "lists"},
}

// FirestoreSpaceReader reads a space's records from Firestore (via dalgo) using
// a collection registry. Each record is read into a generic map so no module
// DBO types are needed.
type FirestoreSpaceReader struct {
	db       dal.DB
	registry []CollectionRef
}

// NewFirestoreSpaceReader builds a reader over db. A nil/empty registry uses
// DefaultCollectionRegistry.
func NewFirestoreSpaceReader(db dal.DB, registry []CollectionRef) *FirestoreSpaceReader {
	if len(registry) == 0 {
		registry = DefaultCollectionRegistry
	}
	return &FirestoreSpaceReader{db: db, registry: registry}
}

// ReadSpaceRecords queries every registered collection under the space and
// returns all records found. A missing collection yields no records (not an
// error): spaces legitimately do not use every module.
func (r *FirestoreSpaceReader) ReadSpaceRecords(ctx context.Context, spaceID coretypes.SpaceID) ([]SpaceRecord, error) {
	var records []SpaceRecord
	for _, ref := range r.registry {
		got, err := r.readCollection(ctx, spaceID, ref)
		if err != nil {
			return nil, fmt.Errorf("failed to read %s/%s of space %s: %w", ref.Module, ref.Collection, spaceID, err)
		}
		records = append(records, got...)
	}
	return records, nil
}

// readCollection reads all records of one space sub-collection into generic maps.
func (r *FirestoreSpaceReader) readCollection(ctx context.Context, spaceID coretypes.SpaceID, ref CollectionRef) ([]SpaceRecord, error) {
	spaceModuleKey := dbo4spaceus.NewSpaceModuleKey(spaceID, ref.Module)
	collectionRef := dal.NewCollectionRef(ref.Collection, "", spaceModuleKey)

	query := dal.From(collectionRef).NewQuery().SelectIntoRecord(func() record.Record {
		return record.NewRecordWithIncompleteKey(ref.Collection, reflect.String, new(map[string]any))
	})

	dalRecords, err := dal.ExecuteQueryAndReadAllToRecords(ctx, query, r.db)
	if err != nil {
		return nil, err
	}

	records := make([]SpaceRecord, 0, len(dalRecords))
	for _, rec := range dalRecords {
		id, _ := rec.Key().ID.(string)
		dataPtr, ok := rec.Data().(*map[string]any)
		if !ok || dataPtr == nil {
			return nil, fmt.Errorf("record %q data is not *map[string]any", id)
		}
		records = append(records, SpaceRecord{
			Module:     ref.Module,
			Collection: ref.Collection,
			ID:         id,
			Data:       *dataPtr,
		})
	}
	return records, nil
}
