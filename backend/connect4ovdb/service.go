package connect4ovdb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sneat-co/ovdb/backend/autosave4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

// Config configures a connect4ovdb Service with all dependencies injected.
type Config struct {
	Store         Store
	GitHub        GitHubClient
	Saver         Saver
	Queue         Queue
	OAuthClientID string
	InstallURL    string
	AuthorizeURL  string
	ApplicationID string
	Clock         func() time.Time
	Random        io.Reader
}

// Service coordinates starting, completing, choosing, stopping, and reading
// automatic repository saving for Sneat Spaces.
type Service struct {
	store         Store
	github        GitHubClient
	saver         Saver
	queue         Queue
	oauthClientID string
	installURL    string
	authorizeURL  string
	applicationID string
	now           func() time.Time
	random        io.Reader

	mu                sync.Mutex
	lastStatusEnqueue map[string]time.Time
}

// NewService constructs a Service with injected seams.
func NewService(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("store is required")
	}
	if cfg.GitHub == nil {
		return nil, errors.New("GitHub client is required")
	}
	if cfg.Saver == nil {
		return nil, errors.New("saver is required")
	}
	if cfg.Queue == nil {
		return nil, errors.New("queue is required")
	}
	if strings.TrimSpace(cfg.OAuthClientID) == "" {
		return nil, errors.New("GitHub OAuth client ID is required")
	}
	if cfg.AuthorizeURL == "" {
		cfg.AuthorizeURL = DefaultGitHubAuthorizeURL
	}
	if cfg.ApplicationID == "" {
		cfg.ApplicationID = DefaultApplicationID
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Random == nil {
		cfg.Random = rand.Reader
	}
	return &Service{
		store:             cfg.Store,
		github:            cfg.GitHub,
		saver:             cfg.Saver,
		queue:             cfg.Queue,
		oauthClientID:     strings.TrimSpace(cfg.OAuthClientID),
		installURL:        strings.TrimSpace(cfg.InstallURL),
		authorizeURL:      strings.TrimSpace(cfg.AuthorizeURL),
		applicationID:     strings.TrimSpace(cfg.ApplicationID),
		now:               cfg.Clock,
		random:            cfg.Random,
		lastStatusEnqueue: make(map[string]time.Time),
	}, nil
}

// Start creates a 1-hour session bound to userID and spaceID and returns
// GitHub's OAuth authorize URL without redirect_uri. Admins only.
func (s *Service) Start(ctx context.Context, userID, spaceID string) (StartResult, error) {
	if err := requireAuthenticated(userID); err != nil {
		return StartResult{}, err
	}
	if err := validateSpaceID(spaceID); err != nil {
		return StartResult{}, err
	}
	if err := s.requireSpaceAdmin(ctx, spaceID, userID); err != nil {
		return StartResult{}, err
	}
	state, err := s.createSessionState(ctx, userID, spaceID)
	if err != nil {
		return StartResult{}, err
	}
	authURL, err := buildAuthorizeURL(s.authorizeURL, s.oauthClientID, state)
	if err != nil {
		return StartResult{}, err
	}
	return StartResult{AuthorizeURL: authURL}, nil
}

// Complete consumes the one-time OAuth state, verifies the caller is still an
// admin of the Space, exchanges code in memory, and stores the eligible private
// repositories and installations on the session for 1 hour.
func (s *Service) Complete(ctx context.Context, userID string, req CompleteRequest) (CompleteResult, error) {
	if err := requireAuthenticated(userID); err != nil {
		return CompleteResult{}, err
	}
	sessionID, nonce, err := parseState(req.State)
	if err != nil {
		return CompleteResult{}, reasonExpired("connection session is invalid or expired")
	}
	isRequestApproval := strings.EqualFold(strings.TrimSpace(req.SetupAction), "request")
	if !isRequestApproval && strings.TrimSpace(req.Code) == "" {
		return CompleteResult{}, fmt.Errorf("%w: GitHub authorization code is required", facade.ErrBadRequest)
	}

	digest := sha256.Sum256([]byte(nonce))
	now := s.now().UTC()
	session, spaceType, err := s.store.ConsumeSession(ctx, sessionID, digest[:], userID, now)
	if err != nil {
		return CompleteResult{}, err
	}
	if isRequestApproval {
		return CompleteResult{}, reasonApprovalPending()
	}

	authz, err := s.github.InspectUserAuthorization(ctx, req.Code)
	if err != nil {
		return CompleteResult{}, mapGitHubError(err)
	}

	installations := make([]InstallationInfo, 0, len(authz.Installations))
	for _, inst := range authz.Installations {
		if inst.ID <= 0 || strings.TrimSpace(inst.AccountLogin) == "" {
			continue
		}
		accountType := inst.AccountType
		if accountType == "" {
			accountType = "User"
		}
		installations = append(installations, InstallationInfo{
			ID:          inst.ID,
			Account:     inst.AccountLogin,
			AccountType: accountType,
		})
	}

	candidates, sawPublic := filterCandidates(authz.Repositories)
	// Queue post-completion cleanup before storing repository/installation lists
	// so they are never kept more than a few minutes past the 1-hour expiry.
	if err := s.queue.Enqueue(ctx, autosave4ovdb.Task{Session: session.ID}, CompletedSessionCleanupDelay); err != nil {
		return CompleteResult{}, fmt.Errorf("enqueue completed session cleanup: %w", err)
	}
	completedAt := s.now().UTC()
	if err := s.store.CompleteSession(ctx, session.ID, completedAt, completedAt.Add(SessionTTL), authz.GitHubUserID, installations, candidates, sawPublic); err != nil {
		return CompleteResult{}, err
	}
	return CompleteResult{
		SpaceID:   session.SpaceID,
		SpaceType: spaceType,
		SessionID: session.ID,
	}, nil
}

// RepoChoices returns the private repositories stored in a completed session,
// plus either an installURL (only when there is no installation) or manageLinks.
func (s *Service) RepoChoices(ctx context.Context, userID, spaceID, sessionID string) (ChoicesResult, error) {
	if err := requireAuthenticated(userID); err != nil {
		return ChoicesResult{}, err
	}
	if err := validateSpaceID(spaceID); err != nil {
		return ChoicesResult{}, err
	}
	if strings.TrimSpace(sessionID) == "" {
		return ChoicesResult{}, fmt.Errorf("%w: sessionID is required", facade.ErrBadRequest)
	}

	session, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			if adminErr := s.requireSpaceAdmin(ctx, spaceID, userID); adminErr != nil {
				return ChoicesResult{}, adminErr
			}
			return ChoicesResult{}, reasonExpired("connection session was not found or expired")
		}
		return ChoicesResult{}, err
	}

	now := s.now().UTC()
	if session.Operation != SessionOperation || session.SpaceID != spaceID {
		if adminErr := s.requireSpaceAdmin(ctx, spaceID, userID); adminErr != nil {
			return ChoicesResult{}, adminErr
		}
		return ChoicesResult{}, reasonExpired("connection session does not match this Space")
	}
	if session.UserID != userID {
		return ChoicesResult{}, reasonDifferentAccount()
	}
	if err := s.requireSpaceAdmin(ctx, spaceID, userID); err != nil {
		return ChoicesResult{}, err
	}
	if session.CompletedAt == nil || session.ChosenAt != nil || !now.Before(session.ExpiresAt) {
		return ChoicesResult{}, reasonExpired("connection session has expired; start connecting again")
	}

	choices := make([]RepoChoice, 0, len(session.Candidates))
	for _, c := range session.Candidates {
		choices = append(choices, RepoChoice{
			RepositoryID: strconv.FormatInt(c.RepositoryID, 10),
			FullName:     c.FullName,
		})
	}

	result := ChoicesResult{
		Choices:     choices,
		ManageLinks: make([]ManageLink, 0, len(session.Installations)),
	}
	if len(choices) == 0 {
		if session.SawPublicRepo {
			result.Reason = ReasonOnlyPublic
		} else {
			result.Reason = ReasonNoRepository
		}
	}

	// Never give the install link when an installation exists: GitHub preselects
	// "All repositories" there.
	if len(session.Installations) == 0 {
		newState, err := s.createSessionState(ctx, userID, spaceID)
		if err != nil {
			return ChoicesResult{}, err
		}
		installURL, err := buildInstallURL(s.installURL, session.GitHubUserID, newState)
		if err != nil {
			return ChoicesResult{}, err
		}
		result.InstallURL = installURL
	} else {
		for _, inst := range session.Installations {
			result.ManageLinks = append(result.ManageLinks, ManageLink{
				Account: inst.Account,
				URL:     buildManageURL(inst),
			})
		}
	}
	return result, nil
}

// ChooseRepo binds the Space to one of the session's candidate repositories,
// consumes the session in the same transaction, and triggers initial full saves.
func (s *Service) ChooseRepo(ctx context.Context, userID string, req ChooseRequest) (Status, error) {
	if err := requireAuthenticated(userID); err != nil {
		return Status{}, err
	}
	if err := validateSpaceID(req.SpaceID); err != nil {
		return Status{}, err
	}
	if strings.TrimSpace(req.SessionID) == "" {
		return Status{}, fmt.Errorf("%w: sessionID is required", facade.ErrBadRequest)
	}
	repoID, err := strconv.ParseInt(strings.TrimSpace(req.RepositoryID), 10, 64)
	if err != nil || repoID <= 0 {
		return Status{}, fmt.Errorf("%w: repositoryID must be a positive integer string", facade.ErrBadRequest)
	}

	now := s.now().UTC()
	grant, err := s.store.ChooseRepo(ctx, req.SpaceID, req.SessionID, userID, repoID, now)
	if err != nil {
		return Status{}, err
	}
	if err := s.saver.StartSaving(ctx, req.SpaceID); err != nil {
		return Status{}, reasonUnknown("could not start saving right now; try again")
	}
	waiting, err := s.store.HasWaitingRecord(ctx, req.SpaceID)
	if err != nil {
		return Status{}, err
	}
	return buildStatus(grant, true, waiting), nil
}

// StopSaving turns automatic saving off and marks the grant revoked. Admins only.
// Repeating StopSaving on an already-off or missing grant is harmless.
func (s *Service) StopSaving(ctx context.Context, userID, spaceID string) (Status, error) {
	if err := requireAuthenticated(userID); err != nil {
		return Status{}, err
	}
	if err := validateSpaceID(spaceID); err != nil {
		return Status{}, err
	}
	if err := s.store.StopSaving(ctx, spaceID, userID, s.now().UTC()); err != nil {
		return Status{}, err
	}
	return Status{State: StateOff, CanManage: true, Waiting: false}, nil
}

// firstSaveGrace is how long the first save may take to show a result before
// Status queues it again.
const firstSaveGrace = 2 * time.Minute

// Status returns the current repository saving status for any member of spaceID.
// When records are waiting on a connected Space, or its first save was lost, it
// also queues a save run at most once a minute per Space on this server.
func (s *Service) Status(ctx context.Context, userID, spaceID string) (Status, error) {
	if err := requireAuthenticated(userID); err != nil {
		return Status{}, err
	}
	if err := validateSpaceID(spaceID); err != nil {
		return Status{}, err
	}
	grant, _, isAdmin, err := s.store.GetStatusData(ctx, spaceID, userID)
	if err != nil {
		return Status{}, err
	}
	state, _ := classifyGrantState(grant)
	waiting := false
	if state != StateOff {
		waiting, err = s.store.HasWaitingRecord(ctx, spaceID)
		if err != nil {
			return Status{}, err
		}
		// A first save that has not finished after a while was probably never queued.
		// Until something has been saved, a normal run saves everything.
		firstSaveLost := state == StateFirstSave && s.now().UTC().Sub(grant.UpdatedAt) >= firstSaveGrace
		if (waiting || firstSaveLost) && isAutoSaveActive(grant) {
			s.maybeEnqueueNormalRun(ctx, spaceID)
		}
	}
	return buildStatus(grant, isAdmin, waiting), nil
}

// CleanupSession deletes an expired repo_saving session or requeues cleanup
// for the remaining lifetime plus one minute if it has not expired yet.
func (s *Service) CleanupSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	requeueAfter, err := s.store.DeleteExpiredSession(ctx, sessionID, s.now().UTC())
	if err != nil {
		return err
	}
	if requeueAfter > 0 {
		return s.queue.Enqueue(ctx, autosave4ovdb.Task{Session: sessionID}, requeueAfter)
	}
	return nil
}

func (s *Service) maybeEnqueueNormalRun(ctx context.Context, spaceID string) {
	now := s.now().UTC()
	if !s.allowStatusEnqueue(spaceID, now) {
		return
	}
	if err := s.queue.Enqueue(ctx, autosave4ovdb.Task{SpaceID: spaceID}, 0); err != nil {
		// Release the slot so a subsequent status read can try again.
		s.mu.Lock()
		delete(s.lastStatusEnqueue, spaceID)
		s.mu.Unlock()
	}
}

func (s *Service) allowStatusEnqueue(spaceID string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.lastStatusEnqueue[spaceID]; ok && now.Sub(last) < StatusEnqueueInterval {
		return false
	}
	if _, exists := s.lastStatusEnqueue[spaceID]; !exists && len(s.lastStatusEnqueue) >= defaultMaxStatusThrottleEntries {
		for k, v := range s.lastStatusEnqueue {
			if now.Sub(v) >= StatusEnqueueInterval {
				delete(s.lastStatusEnqueue, k)
			}
		}
		if len(s.lastStatusEnqueue) >= defaultMaxStatusThrottleEntries {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range s.lastStatusEnqueue {
				if oldestKey == "" || v.Before(oldestTime) {
					oldestKey = k
					oldestTime = v
				}
			}
			delete(s.lastStatusEnqueue, oldestKey)
		}
	}
	s.lastStatusEnqueue[spaceID] = now
	return true
}

func (s *Service) requireSpaceAdmin(ctx context.Context, spaceID, userID string) error {
	isAdmin, err := s.store.IsSpaceAdmin(ctx, spaceID, userID)
	if err != nil {
		return err
	}
	if !isAdmin {
		return fmt.Errorf("%w: only Space admins can manage repository saving", facade.ErrForbidden)
	}
	return nil
}

func (s *Service) createSessionState(ctx context.Context, userID, spaceID string) (string, error) {
	sessionID, err := randomURLToken(s.random, 18)
	if err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	nonce, err := randomURLToken(s.random, 32)
	if err != nil {
		return "", fmt.Errorf("generate session nonce: %w", err)
	}
	// Queue cleanup before creating the session so no session stays without cleanup.
	if err := s.queue.Enqueue(ctx, autosave4ovdb.Task{Session: sessionID}, SessionCleanupDelay); err != nil {
		return "", fmt.Errorf("enqueue session cleanup: %w", err)
	}
	now := s.now().UTC()
	digest := sha256.Sum256([]byte(nonce))
	session := &Session{
		ID:            sessionID,
		ApplicationID: s.applicationID,
		UserID:        userID,
		SpaceID:       spaceID,
		Operation:     SessionOperation,
		NonceHash:     digest[:],
		CreatedAt:     now,
		ExpiresAt:     now.Add(SessionTTL),
	}
	if err := s.store.CreateSession(ctx, session); err != nil {
		return "", err
	}
	return sessionID + "." + nonce, nil
}

func filterCandidates(repos []token4ovdb.UserRepository) ([]RepoCandidate, bool) {
	sawPublic := false
	seen := make(map[int64]bool, len(repos))
	candidates := make([]RepoCandidate, 0, min(len(repos), MaxCandidates))
	for _, r := range repos {
		if !r.Private {
			sawPublic = true
			continue
		}
		if r.Archived || !r.Admin {
			continue
		}
		if r.ID <= 0 || r.InstallationID <= 0 || r.OwnerID <= 0 || strings.TrimSpace(r.FullName) == "" {
			continue
		}
		if seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		candidates = append(candidates, RepoCandidate{
			InstallationID: r.InstallationID,
			RepositoryID:   r.ID,
			OwnerID:        r.OwnerID,
			FullName:       r.FullName,
			DefaultBranch:  strings.TrimSpace(r.DefaultBranch),
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		li := strings.ToLower(candidates[i].FullName)
		lj := strings.ToLower(candidates[j].FullName)
		if li != lj {
			return li < lj
		}
		return candidates[i].RepositoryID < candidates[j].RepositoryID
	})
	if len(candidates) > MaxCandidates {
		candidates = candidates[:MaxCandidates]
	}
	return candidates, sawPublic
}

func buildAuthorizeURL(baseURL, clientID, state string) (string, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("GitHub authorize URL must be an absolute HTTPS URL")
	}
	q := parsed.Query()
	q.Set("client_id", clientID)
	q.Set("state", state)
	// Intentionally omit redirect_uri so GitHub uses the App's configured callback.
	q.Del("redirect_uri")
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

func buildInstallURL(rawBase string, githubUserID int64, state string) (string, error) {
	if strings.TrimSpace(rawBase) == "" {
		return "", errors.New("GitHub App install URL is not configured")
	}
	parsed, err := url.Parse(rawBase)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("GitHub App install URL must be an absolute HTTPS URL")
	}
	trimmed := strings.TrimRight(parsed.Path, "/")
	switch {
	case strings.HasSuffix(trimmed, "/installations/new/permissions"):
		parsed.Path = trimmed
	case strings.HasSuffix(trimmed, "/installations/new"):
		parsed.Path = trimmed + "/permissions"
	case strings.HasSuffix(trimmed, "/installations/select_target"):
		parsed.Path = strings.TrimSuffix(trimmed, "/select_target") + "/new/permissions"
	default:
		parsed.Path = trimmed + "/installations/new/permissions"
	}
	q := url.Values{}
	if githubUserID > 0 {
		q.Set("target_id", strconv.FormatInt(githubUserID, 10))
	}
	q.Set("state", state)
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

func buildManageURL(inst InstallationInfo) string {
	if strings.EqualFold(inst.AccountType, "Organization") {
		return fmt.Sprintf("https://github.com/organizations/%s/settings/installations/%d", url.PathEscape(inst.Account), inst.ID)
	}
	return fmt.Sprintf("https://github.com/settings/installations/%d", inst.ID)
}

func mapGitHubError(err error) error {
	switch {
	case errors.Is(err, token4ovdb.ErrGitHubRateLimited):
		return reasonGitHubBusy()
	case errors.Is(err, token4ovdb.ErrInstallationNotControlled):
		return reasonExpired("GitHub sign-in expired or was already used; try connecting again")
	default:
		return reasonUnknown("could not read your GitHub repositories right now; try again")
	}
}

func classifyGrantState(grant *dbo4ovdb.GitHubGrantDbo) (state string, reason Reason) {
	if grant == nil || grant.Status == dbo4ovdb.GitHubGrantStatusRevoked {
		return StateOff, ""
	}
	if grant.Status == dbo4ovdb.GitHubGrantStatusBroken {
		if grant.AutoSave {
			return StateProblem, normalizeReason(grant.LastFailure)
		}
		if isFinalFailure(grant.LastFailure) || grant.RepositoryID > 0 {
			return StateStopped, normalizeReason(grant.LastFailure)
		}
		return StateOff, ""
	}
	if !grant.AutoSave {
		return StateOff, ""
	}
	if grant.LastSavedAt.IsZero() {
		return StateFirstSave, ""
	}
	return StateOn, ""
}

func isAutoSaveActive(grant *dbo4ovdb.GitHubGrantDbo) bool {
	return grant != nil &&
		grant.AutoSave &&
		grant.Status != dbo4ovdb.GitHubGrantStatusRevoked &&
		grant.RepositoryID > 0 &&
		grant.OwnerID > 0 &&
		grant.InstallationID > 0
}

func isFinalFailure(code string) bool {
	return code == dbo4ovdb.GitHubGrantFailureNotPrivate || code == dbo4ovdb.GitHubGrantFailureOwnerChanged
}

func normalizeReason(code string) Reason {
	switch Reason(code) {
	case ReasonNotPrivate, ReasonOwnerChanged, ReasonNoAccess, ReasonArchived, ReasonProtected, ReasonGitHubBusy:
		return Reason(code)
	default:
		return ReasonUnknown
	}
}

func buildStatus(grant *dbo4ovdb.GitHubGrantDbo, canManage, waiting bool) Status {
	state, reason := classifyGrantState(grant)
	st := Status{
		State:     state,
		CanManage: canManage,
		Waiting:   waiting,
		Reason:    reason,
	}
	if state == StateOff || grant == nil {
		st.Waiting = false
		return st
	}
	if grant.Repo != "" {
		st.Repository = &RepositoryRef{
			FullName: grant.Repo,
			URL:      "https://github.com/" + grant.Repo,
		}
	}
	if !grant.LastSavedAt.IsZero() {
		st.LastSavedAt = grant.LastSavedAt.UTC().Format(time.RFC3339)
	}
	if grant.Repo != "" && grant.LastCommit != "" {
		st.LastCommitURL = fmt.Sprintf("https://github.com/%s/commit/%s", grant.Repo, grant.LastCommit)
	}
	return st
}

func requireAuthenticated(userID string) error {
	if strings.TrimSpace(userID) == "" {
		return fmt.Errorf("%w: sign-in is required", facade.ErrUnauthorized)
	}
	return nil
}

func validateSpaceID(spaceID string) error {
	if err := coretypes.ValidateSpaceID(coretypes.SpaceID(spaceID)); err != nil {
		return fmt.Errorf("%w: %v", facade.ErrBadRequest, err)
	}
	return nil
}

func randomURLToken(reader io.Reader, byteCount int) (string, error) {
	buf := make([]byte, byteCount)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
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
