package onboarding4ovdb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
)

const defaultSessionTTL = 10 * time.Minute

// InstallationVerifier proves the callback user controls the selected GitHub
// App installation and repository. The OAuth user token remains internal to the
// concrete verifier and is never returned to this service.
type InstallationVerifier interface {
	VerifyUserControlsInstallation(ctx context.Context, code string, installationID int64, repo string) error
}
type RepositoryResolver interface {
	ResolveSinglePrivateRepository(context.Context, string) (connection4ovdb.ResolvedRepository, error)
}

type RepositoryOnboarder interface {
	InspectRepository(ctx context.Context, installationID int64, owner, repository string) (RepositoryReceipt, error)
	OpenPullRequest(ctx context.Context, request OpenRequest) (OpenResult, error)
	RefreshOnboarding(ctx context.Context, request StatusRequest) (StatusResult, error)
}

type Service struct {
	sessions            connection4ovdb.SessionStore
	connections         connection4ovdb.Store
	verifier            InstallationVerifier
	provider            RepositoryOnboarder
	cliVersion          string
	now                 func() time.Time
	random              io.Reader
	sessionTTL          time.Duration
	AuthorizeSpaceAdmin func(context.Context, string, string) error
}

func NewService(
	sessions connection4ovdb.SessionStore,
	connections connection4ovdb.Store,
	verifier InstallationVerifier,
	provider RepositoryOnboarder,
	ingitdbCLIVersion string,
) (*Service, error) {
	if sessions == nil || connections == nil || verifier == nil || provider == nil {
		return nil, errors.New("session store, connection store, installation verifier, and provider are required")
	}
	if !cliVersion.MatchString(ingitdbCLIVersion) {
		return nil, errors.New("a pinned InGitDB CLI version is required")
	}
	return &Service{
		sessions: sessions, connections: connections, verifier: verifier, provider: provider,
		cliVersion: ingitdbCLIVersion, now: time.Now, random: rand.Reader, sessionTTL: defaultSessionTTL,
	}, nil
}

type StartRequest struct {
	ApplicationID string
	UserID        string
	SpaceID       string
}

type StartResult struct {
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Start binds trusted application/user/Space identities to an opaque one-time
// state. HTTP adapters must populate these fields from authenticated context,
// not from browser-supplied identity fields.
func (s *Service) Start(ctx context.Context, request StartRequest) (StartResult, error) {
	if strings.TrimSpace(request.ApplicationID) == "" || strings.TrimSpace(request.UserID) == "" || strings.TrimSpace(request.SpaceID) == "" {
		return StartResult{}, errors.New("application, user, and Space identities are required")
	}
	sessionID, err := randomURLToken(s.random, 18)
	if err != nil {
		return StartResult{}, fmt.Errorf("generate connection session id: %w", err)
	}
	nonce, err := randomURLToken(s.random, 32)
	if err != nil {
		return StartResult{}, fmt.Errorf("generate connection session nonce: %w", err)
	}
	now := s.now().UTC()
	digest := sha256.Sum256([]byte(nonce))
	session := &connection4ovdb.Session{
		ID: sessionID, ApplicationID: request.ApplicationID, UserID: request.UserID, SpaceID: request.SpaceID,
		Operation: connection4ovdb.ConnectOperation, NonceHash: digest[:], CreatedAt: now, ExpiresAt: now.Add(s.sessionTTL),
	}
	if err = session.Validate(); err != nil {
		return StartResult{}, err
	}
	if err = s.sessions.CreateSession(ctx, session); err != nil {
		return StartResult{}, fmt.Errorf("create connection session: %w", err)
	}
	return StartResult{State: sessionID + "." + nonce, ExpiresAt: session.ExpiresAt}, nil
}

type CompleteRequest struct {
	ApplicationID  string
	UserID         string
	State          string
	OAuthCode      string
	InstallationID int64
	Owner          string
	Repository     string
}

func (s *Service) Complete(ctx context.Context, request CompleteRequest) (*connection4ovdb.Connection, error) {
	if strings.TrimSpace(request.ApplicationID) == "" || strings.TrimSpace(request.UserID) == "" {
		return nil, errors.New("authenticated application and user identities are required")
	}
	if strings.TrimSpace(request.OAuthCode) == "" {
		return nil, errors.New("OAuth code is required")
	}
	if strings.Contains(request.Owner, "/") || strings.Contains(request.Repository, "/") {
		return nil, errors.New("repository owner and name must be individual path segments")
	}
	sessionID, nonce, err := parseState(request.State)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(nonce))
	now := s.now().UTC()
	session, err := s.sessions.ConsumeSession(ctx, sessionID, digest[:], request.ApplicationID, request.UserID, now)
	if err != nil {
		return nil, fmt.Errorf("consume connection session: %w", err)
	}
	if err = session.Validate(); err != nil {
		return nil, fmt.Errorf("stored connection session is invalid: %w", err)
	}
	if s.AuthorizeSpaceAdmin != nil {
		if err := s.AuthorizeSpaceAdmin(ctx, session.SpaceID, request.UserID); err != nil {
			return nil, fmt.Errorf("recheck Space admin: %w", err)
		}
	}
	resolvedByCallback := false
	if resolver, ok := s.verifier.(RepositoryResolver); ok {
		resolved, resolveErr := resolver.ResolveSinglePrivateRepository(ctx, request.OAuthCode)
		if resolveErr != nil {
			return nil, fmt.Errorf("resolve callback repository: %w", resolveErr)
		}
		request.InstallationID, request.Owner, request.Repository = resolved.InstallationID, resolved.Owner, resolved.Name
		resolvedByCallback = true
	}
	if request.InstallationID <= 0 || strings.TrimSpace(request.Owner) == "" || strings.TrimSpace(request.Repository) == "" {
		return nil, errors.New("resolved installation and repository are required")
	}
	fullName := request.Owner + "/" + request.Repository
	if !resolvedByCallback {
		if err = s.verifier.VerifyUserControlsInstallation(ctx, request.OAuthCode, request.InstallationID, fullName); err != nil {
			return nil, fmt.Errorf("verify GitHub installation control: %w", err)
		}
	}
	repository, err := s.provider.InspectRepository(ctx, request.InstallationID, request.Owner, request.Repository)
	if err != nil {
		return nil, fmt.Errorf("inspect verified repository: %w", err)
	}
	connectionID := repositoryConnectionID(session.ApplicationID, repository.RepositoryID)
	candidate := &connection4ovdb.Connection{
		ID: connectionID, ApplicationID: session.ApplicationID, CreatedByUserID: session.UserID,
		InstallationID: request.InstallationID, RepositoryID: repository.RepositoryID,
		Owner: repository.Owner, Name: repository.Repository, Branch: repository.DefaultBranch,
		SpaceIDs:   []string{session.SpaceID},
		Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingPending, BaseHeadSHA: repository.BaseHeadSHA, StartedAt: now},
		CreatedAt:  now, UpdatedAt: now,
	}
	candidate.Onboarding.PRBranch, err = OnboardingBranch(candidate.ID)
	if err != nil {
		return nil, fmt.Errorf("derive onboarding branch: %w", err)
	}
	if err = candidate.Validate(); err != nil {
		return nil, fmt.Errorf("new repository connection is invalid: %w", err)
	}
	// Atomically create the repository connection or attach this Space to the
	// existing one before the first provider mutation.
	connection, created, err := s.connections.EnsureConnection(ctx, candidate)
	if err != nil {
		return nil, fmt.Errorf("ensure pending repository connection: %w", err)
	}
	if !created {
		if connection.Onboarding.State != connection4ovdb.OnboardingFailed {
			return connection, nil
		}
		retryAt := s.now().UTC()
		connection, err = s.connections.UpdateConnection(ctx, connection.ID, func(current *connection4ovdb.Connection) error {
			current.Onboarding.State = connection4ovdb.OnboardingPending
			current.Onboarding.BaseHeadSHA = repository.BaseHeadSHA
			current.UpdatedAt = retryAt
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("prepare failed onboarding for retry: %w", err)
		}
	}

	opened, err := s.provider.OpenPullRequest(ctx, OpenRequest{
		ConnectionID: connection.ID, Branch: connection.Onboarding.PRBranch, InstallationID: connection.InstallationID,
		Owner: connection.Owner, Repository: connection.Name, InGitDBCLIVersion: s.cliVersion,
		ExpectedRepositoryID: connection.RepositoryID, ExpectedBaseHeadSHA: repository.BaseHeadSHA,
	})
	if err != nil {
		failedAt := s.now().UTC()
		failed, updateErr := s.connections.UpdateConnection(ctx, connection.ID, func(current *connection4ovdb.Connection) error {
			current.Onboarding.State = connection4ovdb.OnboardingFailed
			current.UpdatedAt = failedAt
			return nil
		})
		if updateErr != nil {
			return connection, fmt.Errorf("onboarding failed (%v) and failure state could not be persisted: %w", err, updateErr)
		}
		return failed, err
	}
	receiptAt := s.now().UTC()
	updatedConnection, updateErr := s.connections.UpdateConnection(ctx, connection.ID, func(current *connection4ovdb.Connection) error {
		current.Onboarding.BaseHeadSHA = opened.BaseHeadSHA
		current.Onboarding.ProfilePreexisting = opened.AlreadyExists
		current.Onboarding.PRBranch = opened.Branch
		current.Onboarding.PRHeadSHA = opened.HeadSHA
		current.Onboarding.PRNumber = opened.PRNumber
		current.Onboarding.PRURL = opened.PRURL
		current.UpdatedAt = receiptAt
		if opened.AlreadyExists {
			current.Onboarding.State = connection4ovdb.OnboardingPending
		} else {
			current.Onboarding.State = connection4ovdb.OnboardingPROpen
		}
		return nil
	})
	if updateErr != nil {
		return connection, fmt.Errorf("persist onboarding pull-request receipt: %w", updateErr)
	}
	return updatedConnection, nil
}

type RefreshRequest struct {
	ApplicationID string
	SpaceID       string
	ConnectionID  string
}

func (s *Service) Refresh(ctx context.Context, request RefreshRequest) (*connection4ovdb.Connection, error) {
	if strings.TrimSpace(request.ApplicationID) == "" || strings.TrimSpace(request.SpaceID) == "" {
		return nil, errors.New("application and Space ids are required")
	}
	var connection *connection4ovdb.Connection
	var err error
	if strings.TrimSpace(request.ConnectionID) == "" {
		connection, err = s.connections.GetConnectionForSpace(ctx, request.ApplicationID, request.SpaceID)
	} else {
		connection, err = s.connections.GetConnection(ctx, request.ConnectionID)
	}
	if err != nil {
		return nil, fmt.Errorf("read repository connection: %w", err)
	}
	if err = connection.Validate(); err != nil {
		return nil, fmt.Errorf("stored repository connection is invalid: %w", err)
	}
	if connection.ApplicationID != request.ApplicationID || !containsString(connection.SpaceIDs, request.SpaceID) {
		return nil, errors.New("repository connection does not belong to the authenticated application Space")
	}
	status, err := s.provider.RefreshOnboarding(ctx, StatusRequest{
		InstallationID: connection.InstallationID, Owner: connection.Owner, Repository: connection.Name,
		ExpectedRepositoryID: connection.RepositoryID, DefaultBranch: connection.Branch,
		Branch: connection.Onboarding.PRBranch, PRNumber: connection.Onboarding.PRNumber,
		ExpectedPRHeadSHA: connection.Onboarding.PRHeadSHA, InGitDBCLIVersion: s.cliVersion,
	})
	if err != nil {
		if errors.Is(err, ErrRepositoryDisconnected) {
			updated, updateErr := s.connections.UpdateConnection(ctx, connection.ID, func(current *connection4ovdb.Connection) error {
				current.Onboarding.State = connection4ovdb.OnboardingDisconnected
				current.UpdatedAt = s.now().UTC()
				return nil
			})
			if updateErr == nil {
				return updated, err
			}
		}
		return connection, err
	}
	refreshedAt := s.now().UTC()
	updatedConnection, updateErr := s.connections.UpdateConnection(ctx, connection.ID, func(current *connection4ovdb.Connection) error {
		if current.ApplicationID != request.ApplicationID || current.RepositoryID != connection.RepositoryID || current.Branch != connection.Branch {
			return errors.New("repository connection changed while onboarding status was read")
		}
		if current.Onboarding.PRHeadSHA != "" && status.PRHeadSHA != current.Onboarding.PRHeadSHA {
			return ErrPullRequestHeadMoved
		}
		current.Onboarding.State = status.State
		current.Onboarding.ProfilePreexisting = status.ProfilePreexisting
		current.Onboarding.DefaultHeadSHA = status.DefaultHeadSHA
		current.Onboarding.PRNumber = status.PRNumber
		current.Onboarding.PRURL = status.PRURL
		current.Onboarding.PRHeadSHA = status.PRHeadSHA
		current.Onboarding.MergeCommitSHA = status.MergeCommitSHA
		current.Onboarding.CheckConclusion = status.CheckConclusion
		current.Onboarding.CheckedHeadSHA = status.CheckedHeadSHA
		current.UpdatedAt = refreshedAt
		if status.State == connection4ovdb.OnboardingReady || status.State == connection4ovdb.OnboardingClosedUnmerged {
			completedAt := refreshedAt
			current.Onboarding.CompletedAt = completedAt
		}
		return nil
	})
	if updateErr != nil {
		return connection, fmt.Errorf("persist onboarding status: %w", updateErr)
	}
	return updatedConnection, nil
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func repositoryConnectionID(applicationID string, repositoryID int64) string {
	normalizedApplicationID := strings.ToLower(applicationID)
	applicationBytes := []byte(normalizedApplicationID)
	digest := sha256.Sum256(applicationBytes)
	applicationFingerprint := hex.EncodeToString(digest[:6])
	return fmt.Sprintf("github-%d-%s", repositoryID, applicationFingerprint)
}

func randomURLToken(reader io.Reader, byteCount int) (string, error) {
	buffer := make([]byte, byteCount)
	if _, err := io.ReadFull(reader, buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

func parseState(state string) (sessionID, nonce string, err error) {
	if strings.TrimSpace(state) != state {
		return "", "", errors.New("connection state is invalid")
	}
	sessionID, nonce, found := strings.Cut(state, ".")
	if !found || sessionID == "" || nonce == "" || strings.Contains(nonce, ".") {
		return "", "", errors.New("connection state is invalid")
	}
	if _, err = base64.RawURLEncoding.DecodeString(sessionID); err != nil {
		return "", "", errors.New("connection state session id is invalid")
	}
	if _, err = base64.RawURLEncoding.DecodeString(nonce); err != nil {
		return "", "", errors.New("connection state nonce is invalid")
	}
	return sessionID, nonce, nil
}
