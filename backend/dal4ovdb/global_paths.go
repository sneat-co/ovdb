package dal4ovdb

import (
	"errors"
	"github.com/dal-go/record"
)

// ErrCapacityUninitialized blocks resource allocation until an operator has
// reconciled external resources and explicitly initialized the new namespace.
// Missing counters must never be interpreted as proof of zero external usage.
var ErrCapacityUninitialized = errors.New("OVDB resource capacity namespace is not initialized")

// globalRootKey owns private OVDB coordination and token metadata. Existing
// user and space grants retain their independently scoped authority.
func globalRootKey() *record.Key { return record.NewKeyWithID("ext", "ovdb") }

// CurrentStateKey is the singleton for mutable OVDB operational counters.
func CurrentStateKey() *record.Key { return globalKey("state", "current") }

// CurrentSettingsKey is the singleton for OVDB configuration, separate from state.
func CurrentSettingsKey() *record.Key { return globalKey("settings", "current") }

func globalKey(collection, id string) *record.Key {
	return record.NewKeyWithParentAndID(globalRootKey(), collection, id)
}
