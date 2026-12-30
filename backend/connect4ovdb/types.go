// Package connect4ovdb implements the private-repository connection and status
// flow for saving Sneat Spaces to GitHub.
package connect4ovdb

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"time"

	"github.com/sneat-co/ovdb/backend/autosave4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
)

const (
	// SessionOperation distinguishes private-repo saving sessions from legacy
	// onboarding sessions stored in ext/ovdb/connectionSessions.
	SessionOperation = "repo_saving"

	// DefaultApplicationID is the default Sneat app identifier stored on sessions.
	DefaultApplicationID = "sneat.app"

	// DefaultGitHubAuthorizeURL is GitHub's user OAuth authorization endpoint.
	DefaultGitHubAuthorizeURL = "https://github.com/login/oauth/authorize"

	// DefaultBranch is used when a chosen empty repository has no default branch yet.
	DefaultBranch = "main"

	// SessionTTL bounds both the OAuth state window and the post-sign-in choice window.
	SessionTTL = time.Hour

	// SessionCleanupDelay schedules deletion of an abandoned session after both
	// 1-hour windows (sign-in + repo choice) plus a 5-minute buffer.
	SessionCleanupDelay = 2*SessionTTL + 5*time.Minute

	// CompletedSessionCleanupDelay schedules deletion shortly after a completed
	// session's 1-hour choice window expires so lists are not kept longer.
	CompletedSessionCleanupDelay = SessionTTL + time.Minute

	// SessionCleanupRequeueMargin is added to remaining TTL when a cleanup task
	// runs before the session has expired.
	SessionCleanupRequeueMargin = time.Minute

	// MaxCandidates caps how many private repositories are stored on a session.
	MaxCandidates = 500

	// StatusEnqueueInterval bounds how often repo_saving triggers a normal save
	// run per Space on one server instance.
	StatusEnqueueInterval = time.Minute

	defaultMaxStatusThrottleEntries = 4096
)

// Repo saving status states returned by GET /v0/ovdb/repo_saving and mutations.
const (
	StateOff       = "off"
	StateFirstSave = "first_save"
	StateOn        = "on"
	StateProblem   = "problem"
	StateStopped   = "stopped"
)

// Reason is a stable machine-readable reason code returned in Status, ChoicesResult,
// and coded HTTP error responses.
type Reason string

const (
	ReasonNoRepository     Reason = "no_repository"
	ReasonOnlyPublic       Reason = "only_public"
	ReasonApprovalPending  Reason = "approval_pending"
	ReasonSessionExpired   Reason = "session_expired"
	ReasonDifferentAccount Reason = "different_account"
	ReasonNotPrivate       Reason = "not_private"
	ReasonOwnerChanged     Reason = "owner_changed"
	ReasonNoAccess         Reason = "no_access"
	ReasonArchived         Reason = "archived"
	ReasonProtected        Reason = "protected"
	ReasonGitHubBusy       Reason = "github_busy"
	ReasonUnknown          Reason = "unknown"
)

// ErrSessionNotFound is returned by Store.GetSession when no session exists.
var ErrSessionNotFound = errors.New("connection session not found")

// ReasonError carries a stable Reason code and HTTP status for API error responses.
type ReasonError struct {
	Reason     Reason
	Message    string
	HTTPStatus int
}

func (e *ReasonError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return string(e.Reason)
}

// NewReasonError builds a coded domain error with an HTTP status code.
func NewReasonError(status int, reason Reason, message string) *ReasonError {
	return &ReasonError{
		Reason:     reason,
		Message:    message,
		HTTPStatus: status,
	}
}

func reasonExpired(msg string) error {
	return NewReasonError(http.StatusGone, ReasonSessionExpired, msg)
}

func reasonDifferentAccount() error {
	return NewReasonError(http.StatusForbidden, ReasonDifferentAccount, "sign in with the Sneat account that started connecting GitHub")
}

func reasonApprovalPending() error {
	return NewReasonError(http.StatusConflict, ReasonApprovalPending, "organisation administrator approval is pending on GitHub")
}

func reasonNoAccess(msg string) error {
	return NewReasonError(http.StatusForbidden, ReasonNoAccess, msg)
}

func reasonGitHubBusy() error {
	return NewReasonError(http.StatusServiceUnavailable, ReasonGitHubBusy, "GitHub is busy right now; try again in a moment")
}

func reasonUnknown(msg string) error {
	return NewReasonError(http.StatusServiceUnavailable, ReasonUnknown, msg)
}

// RepoCandidate is one verified private, non-archived repository where the
// signed-in GitHub user has admin permission.
type RepoCandidate struct {
	InstallationID int64  `json:"installationID" firestore:"installationId"`
	RepositoryID   int64  `json:"repositoryID" firestore:"repositoryId"`
	OwnerID        int64  `json:"ownerID" firestore:"ownerId"`
	FullName       string `json:"fullName" firestore:"fullName"`
	DefaultBranch  string `json:"defaultBranch,omitempty" firestore:"defaultBranch,omitempty"`
}

// InstallationInfo describes an existing GitHub App installation visible to the user.
type InstallationInfo struct {
	ID          int64  `json:"id" firestore:"id"`
	Account     string `json:"account" firestore:"account"`
	AccountType string `json:"accountType" firestore:"accountType"`
}

// Session is stored at ext/ovdb/connectionSessions/{id}. It stores only the
// SHA-256 hash of the state nonce and never stores a GitHub token.
type Session struct {
	ID                 string             `json:"id" firestore:"id"`
	ApplicationID      string             `json:"applicationId" firestore:"applicationId"`
	UserID             string             `json:"userId" firestore:"userId"`
	SpaceID            string             `json:"spaceId" firestore:"spaceId"`
	Operation          string             `json:"operation" firestore:"operation"`
	NonceHash          []byte             `json:"nonceHash" firestore:"nonceHash"`
	CreatedAt          time.Time          `json:"createdAt" firestore:"createdAt"`
	ExpiresAt          time.Time          `json:"expiresAt" firestore:"expiresAt"`
	ConsumedAt         *time.Time         `json:"consumedAt,omitempty" firestore:"consumedAt,omitempty"`
	CompletedAt        *time.Time         `json:"completedAt,omitempty" firestore:"completedAt,omitempty"`
	ChosenAt           *time.Time         `json:"chosenAt,omitempty" firestore:"chosenAt,omitempty"`
	ChosenRepositoryID int64              `json:"chosenRepositoryId,omitempty" firestore:"chosenRepositoryId,omitempty"`
	GitHubUserID       int64              `json:"githubUserId,omitempty" firestore:"githubUserId,omitempty"`
	Installations      []InstallationInfo `json:"installations,omitempty" firestore:"installations,omitempty"`
	Candidates         []RepoCandidate    `json:"candidates,omitempty" firestore:"candidates,omitempty"`
	SawPublicRepo      bool               `json:"sawPublicRepo,omitempty" firestore:"sawPublicRepo,omitempty"`
}

// NonceHashMatches compares two SHA-256 nonce digests in constant time.
func NonceHashMatches(expected, actual []byte) bool {
	return len(expected) == 32 && len(actual) == 32 && subtle.ConstantTimeCompare(expected, actual) == 1
}

// RepositoryRef identifies the connected GitHub repository in Status.
type RepositoryRef struct {
	FullName string `json:"fullName"`
	URL      string `json:"url"`
}

// Status is returned by GET /v0/ovdb/repo_saving, POST /v0/ovdb/choose_repo,
// and POST /v0/ovdb/stop_repo_saving.
type Status struct {
	State         string         `json:"state"`
	CanManage     bool           `json:"canManage"`
	Repository    *RepositoryRef `json:"repository,omitempty"`
	LastSavedAt   string         `json:"lastSavedAt,omitempty"`
	LastCommitURL string         `json:"lastCommitURL,omitempty"`
	Waiting       bool           `json:"waiting"`
	Reason        Reason         `json:"reason,omitempty"`
}

// StartResult is returned by POST /v0/ovdb/start_repo_saving.
type StartResult struct {
	AuthorizeURL string `json:"authorizeURL"`
}

// CompleteRequest carries the callback parameters from /auth/github/app.
// InstallationID is intentionally not accepted for trust decisions.
type CompleteRequest struct {
	State       string
	Code        string
	SetupAction string
}

// CompleteResult is returned by POST /v0/ovdb/complete_repo_sign_in.
type CompleteResult struct {
	SpaceID   string `json:"spaceID"`
	SpaceType string `json:"spaceType"`
	SessionID string `json:"sessionID"`
}

// RepoChoice is one selectable repository returned by GET /v0/ovdb/repo_choices.
type RepoChoice struct {
	RepositoryID string `json:"repositoryID"`
	FullName     string `json:"fullName"`
}

// ManageLink opens the GitHub settings page of an existing App installation.
type ManageLink struct {
	Account string `json:"account"`
	URL     string `json:"url"`
}

// ChoicesResult is returned by GET /v0/ovdb/repo_choices.
type ChoicesResult struct {
	Choices     []RepoChoice `json:"choices"`
	InstallURL  string       `json:"installURL,omitempty"`
	ManageLinks []ManageLink `json:"manageLinks"`
	Reason      Reason       `json:"reason,omitempty"`
}

// ChooseRequest selects one candidate repository from a completed session.
type ChooseRequest struct {
	SpaceID      string
	SessionID    string
	RepositoryID string
}

// GitHubClient exchanges an OAuth callback code in memory and lists the user's
// GitHub ID, App installations, and accessible repositories.
type GitHubClient interface {
	InspectUserAuthorization(ctx context.Context, code string) (token4ovdb.UserAuthorization, error)
}

// Saver starts background saving for a Space after a repository is chosen.
type Saver interface {
	StartSaving(ctx context.Context, spaceID string) error
}

// Store persists sessions, grants, waiting checks, and Space membership checks.
type Store interface {
	CreateSession(ctx context.Context, session *Session) error
	DeleteExpiredSession(ctx context.Context, id string, now time.Time) (requeueAfter time.Duration, err error)
	ConsumeSession(ctx context.Context, id string, nonceHash []byte, userID string, now time.Time) (session *Session, spaceType string, err error)
	CompleteSession(ctx context.Context, id string, completedAt, expiresAt time.Time, githubUserID int64, installations []InstallationInfo, candidates []RepoCandidate, sawPublic bool) error
	GetSession(ctx context.Context, id string) (*Session, error)
	ChooseRepo(ctx context.Context, spaceID, sessionID, userID string, repositoryID int64, now time.Time) (*dbo4ovdb.GitHubGrantDbo, error)
	StopSaving(ctx context.Context, spaceID, userID string, now time.Time) error
	GetStatusData(ctx context.Context, spaceID, userID string) (grant *dbo4ovdb.GitHubGrantDbo, isMember, isAdmin bool, err error)
	IsSpaceAdmin(ctx context.Context, spaceID, userID string) (bool, error)
	HasWaitingRecord(ctx context.Context, spaceID string) (bool, error)
}

// Queue enqueues normal background save tasks when status sees waiting records.
type Queue interface {
	Enqueue(ctx context.Context, task autosave4ovdb.Task, delay time.Duration) error
}
