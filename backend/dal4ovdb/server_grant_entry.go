package dal4ovdb

import (
	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/dalgo/record"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

// ServerGrantEntry is a record wrapper for the OVDB-server grant doc of a space.
type ServerGrantEntry = record.DataWithID[string, *dbo4ovdb.ServerGrantDbo]

// NewServerGrantKey creates a key for the /spaces/{spaceID}/ext/ovdb/grants/server doc.
func NewServerGrantKey(spaceID coretypes.SpaceID) *dal.Key {
	return dbo4spaceus.NewSpaceModuleItemKey(spaceID, const4ovdb.ExtensionID, const4ovdb.GrantsCollection, const4ovdb.ServerGrantID)
}

// NewServerGrantEntry creates a ServerGrantEntry with an empty DBO.
func NewServerGrantEntry(spaceID coretypes.SpaceID) ServerGrantEntry {
	return NewServerGrantEntryWithData(spaceID, new(dbo4ovdb.ServerGrantDbo))
}

// NewServerGrantEntryWithData creates a ServerGrantEntry with the given DBO.
func NewServerGrantEntryWithData(spaceID coretypes.SpaceID, data *dbo4ovdb.ServerGrantDbo) (grant ServerGrantEntry) {
	key := NewServerGrantKey(spaceID)
	grant.ID = const4ovdb.ServerGrantID
	grant.FullID = string(spaceID) + ":" + const4ovdb.ServerGrantID
	grant.Key = key
	grant.Data = data
	grant.Record = dal.NewRecordWithData(key, data)
	return grant
}
