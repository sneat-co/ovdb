// Package connection4ovdb defines the provider-neutral control-plane contract
// for a connected repository and its data-free onboarding attempt.
//
// This package intentionally contains no GitHub client, Firestore dependency,
// or Space snapshot types. Implementations may persist these records, but must
// never persist provider access tokens or exported record data.
package connection4ovdb

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

type ResolvedRepository struct {
	InstallationID int64
	RepositoryID   int64
	Owner          string
	Name           string
}

// OnboardingState describes progress of the data-free repository setup.
type OnboardingState string

const (
	OnboardingPending        OnboardingState = "pending"
	OnboardingPROpen         OnboardingState = "pr_open"
	OnboardingValidating     OnboardingState = "validating"
	OnboardingReadyToMerge   OnboardingState = "ready_to_merge"
	OnboardingReady          OnboardingState = "ready"
	OnboardingChecksFailed   OnboardingState = "checks_failed"
	OnboardingClosedUnmerged OnboardingState = "closed_unmerged"
	OnboardingFailed         OnboardingState = "failed"
	OnboardingDisconnected   OnboardingState = "disconnected"
)

// CheckConclusion is the provider check result correlated to one exact head.
// Empty means that no conclusion has been observed yet.
type CheckConclusion string

const (
	CheckSuccess        CheckConclusion = "success"
	CheckFailure        CheckConclusion = "failure"
	CheckNeutral        CheckConclusion = "neutral"
	CheckCancelled      CheckConclusion = "cancelled"
	CheckTimedOut       CheckConclusion = "timed_out"
	CheckSkipped        CheckConclusion = "skipped"
	CheckStale          CheckConclusion = "stale"
	CheckActionRequired CheckConclusion = "action_required"
)

// Connection is durable control metadata for one provider repository. SpaceIDs
// permits multiple Spaces to share one repository and branch.
type Connection struct {
	ID              string     `json:"id" firestore:"id"`
	ApplicationID   string     `json:"applicationId" firestore:"applicationId"`
	CreatedByUserID string     `json:"createdByUserId" firestore:"createdByUserId"`
	InstallationID  int64      `json:"installationId" firestore:"installationId"`
	RepositoryID    int64      `json:"repositoryId" firestore:"repositoryId"`
	Owner           string     `json:"owner" firestore:"owner"`
	Name            string     `json:"name" firestore:"name"`
	Branch          string     `json:"branch" firestore:"branch"`
	SpaceIDs        []string   `json:"spaceIds" firestore:"spaceIds"`
	Onboarding      Onboarding `json:"onboarding" firestore:"onboarding"`
	CreatedAt       time.Time  `json:"createdAt" firestore:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt" firestore:"updatedAt"`
}

// Onboarding records only the repository/PR/check receipt needed to gate a
// later export. It deliberately has no snapshot or credential field.
type Onboarding struct {
	State              OnboardingState `json:"state" firestore:"state"`
	ProfilePreexisting bool            `json:"profilePreexisting,omitempty" firestore:"profilePreexisting,omitempty"`
	BaseHeadSHA        string          `json:"baseHeadSha,omitempty" firestore:"baseHeadSha,omitempty"`
	PRNumber           int             `json:"prNumber,omitempty" firestore:"prNumber,omitempty"`
	PRURL              string          `json:"prUrl,omitempty" firestore:"prUrl,omitempty"`
	PRBranch           string          `json:"prBranch,omitempty" firestore:"prBranch,omitempty"`
	PRHeadSHA          string          `json:"prHeadSha,omitempty" firestore:"prHeadSha,omitempty"`
	MergeCommitSHA     string          `json:"mergeCommitSha,omitempty" firestore:"mergeCommitSha,omitempty"`
	DefaultHeadSHA     string          `json:"defaultHeadSha,omitempty" firestore:"defaultHeadSha,omitempty"`
	CheckConclusion    CheckConclusion `json:"checkConclusion,omitempty" firestore:"checkConclusion,omitempty"`
	CheckedHeadSHA     string          `json:"checkedHeadSha,omitempty" firestore:"checkedHeadSha,omitempty"`
	StartedAt          time.Time       `json:"startedAt,omitempty" firestore:"startedAt,omitempty"`
	CompletedAt        time.Time       `json:"completedAt,omitempty" firestore:"completedAt,omitempty"`
}

// Validate checks control metadata and the invariant that a ready check is
// tied to the exact PR head. It does not validate provider API state.
func (c Connection) Validate() error {
	if strings.TrimSpace(c.ID) == "" {
		return errors.New("connection id is required")
	}
	if strings.TrimSpace(c.ApplicationID) == "" {
		return errors.New("application id is required")
	}
	if strings.TrimSpace(c.CreatedByUserID) == "" {
		return errors.New("creating user id is required")
	}
	if c.InstallationID <= 0 {
		return errors.New("installation id must be positive")
	}
	if c.RepositoryID <= 0 {
		return errors.New("repository id must be positive")
	}
	if strings.TrimSpace(c.Owner) == "" || strings.TrimSpace(c.Name) == "" {
		return errors.New("repository owner and name are required")
	}
	if strings.TrimSpace(c.Branch) == "" {
		return errors.New("branch is required")
	}
	if len(c.SpaceIDs) == 0 {
		return errors.New("at least one space id is required")
	}
	if err := c.Onboarding.Validate(); err != nil {
		return fmt.Errorf("onboarding: %w", err)
	}
	return nil
}

func (o Onboarding) Validate() error {
	switch o.State {
	case OnboardingPending, OnboardingPROpen, OnboardingValidating, OnboardingReadyToMerge, OnboardingReady, OnboardingChecksFailed, OnboardingClosedUnmerged, OnboardingFailed, OnboardingDisconnected:
	default:
		return fmt.Errorf("invalid onboarding state %q", o.State)
	}
	if o.State == OnboardingReadyToMerge {
		if o.PRHeadSHA == "" || o.CheckedHeadSHA == "" || o.PRHeadSHA != o.CheckedHeadSHA {
			return errors.New("ready-to-merge onboarding must check its exact PR head")
		}
		if o.CheckConclusion != CheckSuccess {
			return errors.New("ready-to-merge onboarding requires a successful check")
		}
	}
	if o.State == OnboardingReady {
		if !o.ProfilePreexisting && (o.PRHeadSHA == "" || o.MergeCommitSHA == "") {
			return errors.New("ready onboarding must record pull-request and merge commits")
		}
		if o.DefaultHeadSHA == "" || o.CheckedHeadSHA == "" || o.DefaultHeadSHA != o.CheckedHeadSHA {
			return errors.New("ready onboarding must check the exact current default-branch head")
		}
		if o.CheckConclusion != CheckSuccess {
			return errors.New("ready onboarding requires a successful default-branch check")
		}
	}
	return nil
}
