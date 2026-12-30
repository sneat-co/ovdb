package dbo4ovdb

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/strongo/strongoapp/with"
	"github.com/strongo/validation"
)

// GitHub grant statuses. See "Decision 2 — Grant model" in
// backstage/docs/roadmaps/ovdb-access-tokens-grants.md
const (
	// GitHubGrantStatusActive means the grant is expected to be usable.
	GitHubGrantStatusActive = "active"

	// GitHubGrantStatusRevoked means the grant was explicitly revoked by a space admin.
	GitHubGrantStatusRevoked = "revoked"

	// GitHubGrantStatusBroken means the last attempt to use the grant failed
	// (e.g. the GitHub App was uninstalled or the repo removed from the installation).
	GitHubGrantStatusBroken = "broken"

	// Stable short failure codes recorded in GitHubGrantDbo.LastFailure.
	GitHubGrantFailureNotPrivate   = "not_private"
	GitHubGrantFailureOwnerChanged = "owner_changed"
	GitHubGrantFailureNoAccess     = "no_access"
	GitHubGrantFailureArchived     = "archived"
	GitHubGrantFailureProtected    = "protected"
)

// repoRegexp validates "owner/name" GitHub repository references.
// Owner: alphanumeric + hyphens (GitHub login rules, loosened to avoid false negatives).
// Name: word chars, dots and hyphens.
var repoRegexp = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?/[a-zA-Z0-9._-]+$`)

// ValidateRepo checks a GitHub repo reference is in the "owner/name" format.
func ValidateRepo(repo string) error {
	if strings.TrimSpace(repo) == "" {
		return validation.NewErrRecordIsMissingRequiredField("repo")
	}
	if !repoRegexp.MatchString(repo) {
		return validation.NewErrBadRecordFieldValue("repo", fmt.Sprintf(`expected "owner/name" GitHub repo reference, got: %q`, repo))
	}
	return nil
}

// SplitRepo splits an already validated "owner/name" repo reference.
func SplitRepo(repo string) (owner, name string) {
	if i := strings.IndexByte(repo, '/'); i >= 0 {
		return repo[:i], repo[i+1:]
	}
	return repo, ""
}

// GitHubGrantDbo is the Firestore doc at /spaces/{spaceID}/ext/ovdb/grants/github.
// It binds a space to a single GitHub repo through a GitHub App installation.
// It is control-plane metadata and holds NO secrets: installation IDs and repo
// names are not secrets; installation tokens are never persisted.
type GitHubGrantDbo struct {
	with.CreatedFields
	with.UpdatedFields

	// InstallationID is the GitHub App installation ID the grant is bound to.
	InstallationID int64 `json:"installationID" firestore:"installationID"`

	// Repo is the GitHub repository in "owner/name" format.
	Repo string `json:"repo" firestore:"repo"`

	// Branch the backend is allowed to write to (default "main").
	Branch string `json:"branch" firestore:"branch"`

	// Status is one of GitHubGrantStatus* constants.
	Status string `json:"status" firestore:"status"`

	// LastFailure holds a short description of the last failure that marked
	// the grant as broken/revoked. Empty for healthy grants.
	LastFailure string `json:"lastFailure,omitempty" firestore:"lastFailure,omitempty"`

	// LastVerifiedAt is when a Firestore↔GitHub verify last ran for this grant
	// (mode-3 mirror-consistency check, Decision 2 "lastVerifiedAt"). Zero until
	// the first verify. Control-plane metadata only — never data.
	LastVerifiedAt time.Time `json:"lastVerifiedAt,omitempty" firestore:"lastVerifiedAt,omitempty"`

	// LastVerifyInSync records the outcome of the verify at LastVerifiedAt: true
	// when Firestore and GitHub matched, false when drift was found.
	LastVerifyInSync bool `json:"lastVerifyInSync,omitempty" firestore:"lastVerifyInSync,omitempty"`

	// LastVerifyDivergences is the number of divergences found at LastVerifiedAt
	// (0 when in sync). Lets the UI show "N records out of sync" without re-running.
	LastVerifyDivergences int `json:"lastVerifyDivergences,omitempty" firestore:"lastVerifyDivergences,omitempty"`

	// AutoSave enables automatic commits to the connected repository whenever
	// allowlisted Space records change.
	AutoSave bool `json:"autoSave,omitempty" firestore:"autoSave,omitempty"`

	// RepositoryID is the numeric GitHub repository ID (survives renames).
	RepositoryID int64 `json:"repositoryID,omitempty" firestore:"repositoryID,omitempty"`

	// OwnerID is the numeric GitHub user/organisation ID that owned the repository
	// when connected. Saving stops if the owner changes.
	OwnerID int64 `json:"ownerID,omitempty" firestore:"ownerID,omitempty"`

	// LastSavedAt is when the last automatic save commit succeeded.
	LastSavedAt time.Time `json:"lastSavedAt,omitempty" firestore:"lastSavedAt,omitempty"`

	// LastCommit is the Git commit SHA of the last automatic save commit.
	LastCommit string `json:"lastCommit,omitempty" firestore:"lastCommit,omitempty"`
}

// Validate returns an error if the grant record is not valid.
func (v *GitHubGrantDbo) Validate() error {
	if err := v.CreatedFields.Validate(); err != nil {
		return err
	}
	if v.InstallationID <= 0 {
		return validation.NewErrBadRecordFieldValue("installationID", fmt.Sprintf("must be a positive integer, got: %d", v.InstallationID))
	}
	if v.RepositoryID < 0 {
		return validation.NewErrBadRecordFieldValue("repositoryID", fmt.Sprintf("must be non-negative, got: %d", v.RepositoryID))
	}
	if v.OwnerID < 0 {
		return validation.NewErrBadRecordFieldValue("ownerID", fmt.Sprintf("must be non-negative, got: %d", v.OwnerID))
	}
	if err := ValidateRepo(v.Repo); err != nil {
		return err
	}
	if strings.TrimSpace(v.Branch) == "" {
		return validation.NewErrRecordIsMissingRequiredField("branch")
	}
	switch v.Status {
	case GitHubGrantStatusActive, GitHubGrantStatusRevoked, GitHubGrantStatusBroken: // OK
	case "":
		return validation.NewErrRecordIsMissingRequiredField("status")
	default:
		return validation.NewErrBadRecordFieldValue("status", fmt.Sprintf("unexpected value: %s", v.Status))
	}
	return nil
}
