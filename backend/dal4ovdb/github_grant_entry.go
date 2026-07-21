package dal4ovdb

import (
	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/dalgo/record"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

// GitHubGrantEntry is a record wrapper for the GitHub grant doc of a space.
type GitHubGrantEntry = record.DataWithID[string, *dbo4ovdb.GitHubGrantDbo]

// NewGitHubGrantKey creates a key for the /spaces/{spaceID}/ext/ovdb/grants/github doc.
func NewGitHubGrantKey(spaceID coretypes.SpaceID) *dal.Key {
	return dbo4spaceus.NewSpaceModuleItemKey(spaceID, const4ovdb.ExtensionID, const4ovdb.GrantsCollection, const4ovdb.GitHubGrantID)
}

// NewGitHubGrantEntry creates a GitHubGrantEntry with an empty DBO.
func NewGitHubGrantEntry(spaceID coretypes.SpaceID) GitHubGrantEntry {
	return NewGitHubGrantEntryWithData(spaceID, new(dbo4ovdb.GitHubGrantDbo))
}

// NewGitHubGrantEntryWithData creates a GitHubGrantEntry with the given DBO.
func NewGitHubGrantEntryWithData(spaceID coretypes.SpaceID, data *dbo4ovdb.GitHubGrantDbo) (grant GitHubGrantEntry) {
	key := NewGitHubGrantKey(spaceID)
	grant.ID = const4ovdb.GitHubGrantID
	grant.FullID = string(spaceID) + ":" + const4ovdb.GitHubGrantID
	grant.Key = key
	grant.Data = data
	grant.Record = dal.NewRecordWithData(key, data)
	return grant
}
