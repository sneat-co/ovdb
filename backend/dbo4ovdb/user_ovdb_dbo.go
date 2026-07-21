package dbo4ovdb

import (
	"fmt"

	"github.com/strongo/strongoapp/with"
	"github.com/strongo/validation"
)

// UserOvdbSpaceCredentials holds per-space OVDB access credentials for a user.
// Stored inside UserOvdbDbo.Credentials keyed by spaceID.
type UserOvdbSpaceCredentials struct {
	// HostURL is an optional per-user override of the space grant's hostUrl
	// (e.g. different port-forward). When empty the space grant's HostURL is used.
	HostURL string `json:"hostUrl,omitempty" firestore:"hostUrl,omitempty"`

	// Token is the OVDB bearer token — SECRET.
	// This field is user-private (Firestore rules restrict users/{uid} to the owning user).
	// It is NEVER copied to space-level records.
	Token string `json:"token" firestore:"token"`

	with.CreatedFields
}

// Validate checks that the credential entry is valid.
func (v *UserOvdbSpaceCredentials) Validate() error {
	if v.Token == "" {
		return validation.NewErrRecordIsMissingRequiredField("token")
	}
	if v.HostURL != "" {
		if err := ValidateOvdbHostURL(v.HostURL); err != nil {
			return err
		}
	}
	return nil
}

// UserOvdbDbo is the Firestore doc at users/{uid}/ext/ovdb.
// Firestore rules restrict the entire users/{uid} subtree to the owning user,
// so tokens stored here are user-private.
type UserOvdbDbo struct {
	// Credentials holds per-space OVDB access credentials, keyed by spaceID.
	Credentials map[string]*UserOvdbSpaceCredentials `json:"credentials,omitempty" firestore:"credentials,omitempty"`
}

// Validate checks that all credential entries are valid.
func (v *UserOvdbDbo) Validate() error {
	for spaceID, creds := range v.Credentials {
		if spaceID == "" {
			return validation.NewErrBadRecordFieldValue("credentials", "has empty spaceID key")
		}
		if creds == nil {
			return validation.NewErrBadRecordFieldValue(fmt.Sprintf("credentials[%s]", spaceID), "must not be nil")
		}
		if err := creds.Validate(); err != nil {
			return validation.NewErrBadRecordFieldValue(fmt.Sprintf("credentials[%s]", spaceID), err.Error())
		}
	}
	return nil
}
