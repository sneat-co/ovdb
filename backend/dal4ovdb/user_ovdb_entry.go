package dal4ovdb

import (
	"github.com/dal-go/dalgo/record"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/userus/dal4userus"
)

// UserOvdbEntry is a record wrapper for the user's OVDB extension doc
// at users/{uid}/ext/ovdb.
type UserOvdbEntry = record.DataWithID[string, *dbo4ovdb.UserOvdbDbo]

// NewUserOvdbEntry creates a UserOvdbEntry for the given user with an empty DBO.
func NewUserOvdbEntry(userID string) UserOvdbEntry {
	key := dal4userus.NewUserExtKey(userID, const4ovdb.ExtensionID)
	return record.NewDataWithID(userID, key, new(dbo4ovdb.UserOvdbDbo))
}
