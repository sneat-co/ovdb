package dbo4ovdb

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/strongo/strongoapp/with"
	"github.com/strongo/validation"
)

// Grant status constants shared across grant types (GitHub, server, …).
// Values are identical to the GitHubGrant* constants kept for backward compatibility;
// prefer these aliases for new code.
const (
	// GrantStatusActive means the grant is expected to be usable.
	GrantStatusActive = GitHubGrantStatusActive

	// GrantStatusRevoked means the grant was explicitly revoked by a space admin.
	GrantStatusRevoked = GitHubGrantStatusRevoked

	// GrantStatusBroken means the last attempt to use the grant failed.
	GrantStatusBroken = GitHubGrantStatusBroken
)

// databaseIDRegexp validates OpenVaultDB database IDs.
// Must start with alphanumeric; remainder may be alphanumeric, underscores, or hyphens.
var databaseIDRegexp = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

// ValidateOvdbHostURL validates the host URL of an OVDB server.
// Rules: non-empty; parses via url.Parse; scheme must be http or https;
// Host must be non-empty; no fragment; no embedded userinfo.
// Trailing slashes are not rejected here — callers should normalize (trim) before storage.
func ValidateOvdbHostURL(hostURL string) error {
	if strings.TrimSpace(hostURL) == "" {
		return validation.NewErrRecordIsMissingRequiredField("hostUrl")
	}
	u, err := url.Parse(hostURL)
	if err != nil {
		return validation.NewErrBadRecordFieldValue("hostUrl", fmt.Sprintf("not a valid URL: %v", err))
	}
	switch u.Scheme {
	case "http", "https": // OK
	case "":
		return validation.NewErrBadRecordFieldValue("hostUrl", "URL must have a scheme (http or https)")
	default:
		return validation.NewErrBadRecordFieldValue("hostUrl", fmt.Sprintf("scheme must be http or https, got: %q", u.Scheme))
	}
	if u.Host == "" {
		return validation.NewErrBadRecordFieldValue("hostUrl", "URL must have a non-empty host")
	}
	if u.User != nil {
		return validation.NewErrBadRecordFieldValue("hostUrl", "URL must not contain userinfo (username/password)")
	}
	if u.Fragment != "" {
		return validation.NewErrBadRecordFieldValue("hostUrl", "URL must not contain a fragment")
	}
	return nil
}

// ValidateOvdbDatabaseID validates an OpenVaultDB database ID.
// Must match ^[a-zA-Z0-9][a-zA-Z0-9_-]*$.
func ValidateOvdbDatabaseID(id string) error {
	if strings.TrimSpace(id) == "" {
		return validation.NewErrRecordIsMissingRequiredField("databaseId")
	}
	if !databaseIDRegexp.MatchString(id) {
		return validation.NewErrBadRecordFieldValue("databaseId",
			fmt.Sprintf("must match ^[a-zA-Z0-9][a-zA-Z0-9_-]*$, got: %q", id))
	}
	return nil
}

// ServerGrantDbo is the Firestore doc at /spaces/{spaceID}/ext/ovdb/grants/server.
// It binds a space to one OpenVaultDB server database.
// Control-plane metadata only — NO secrets (host URL and database ID are not secrets;
// tokens are never stored here).
type ServerGrantDbo struct {
	with.CreatedFields
	with.UpdatedFields

	// HostURL is the base URL of the OVDB server, e.g. http://127.0.0.1:6832.
	// Matches the sneat-cli OPENVAULTDB_URL convention.
	// Trailing slash is trimmed on write.
	HostURL string `json:"hostUrl" firestore:"hostUrl"`

	// DatabaseID is the OVDB database name (matches OPENVAULTDB_DB in sneat-cli).
	// Must satisfy ^[a-zA-Z0-9][a-zA-Z0-9_-]*$.
	DatabaseID string `json:"databaseId" firestore:"databaseId"`

	// Status is one of GrantStatus* constants (active / revoked / broken).
	Status string `json:"status" firestore:"status"`

	// LastFailure holds a short description of the last failure that marked
	// the grant broken/revoked. Empty for healthy grants.
	LastFailure string `json:"lastFailure,omitempty" firestore:"lastFailure,omitempty"`
}

// Validate returns an error if the grant record is not valid.
func (v *ServerGrantDbo) Validate() error {
	if err := v.CreatedFields.Validate(); err != nil {
		return err
	}
	if err := ValidateOvdbHostURL(v.HostURL); err != nil {
		return err
	}
	if err := ValidateOvdbDatabaseID(v.DatabaseID); err != nil {
		return err
	}
	switch v.Status {
	case GrantStatusActive, GrantStatusRevoked, GrantStatusBroken: // OK
	case "":
		return validation.NewErrRecordIsMissingRequiredField("status")
	default:
		return validation.NewErrBadRecordFieldValue("status", fmt.Sprintf("unexpected value: %s", v.Status))
	}
	return nil
}
