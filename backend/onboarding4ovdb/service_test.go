package onboarding4ovdb

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
)

type memorySessions struct{ session *connection4ovdb.Session }

func (s *memorySessions) CreateSession(_ context.Context, session *connection4ovdb.Session) error {
	copy := *session
	copy.NonceHash = append([]byte(nil), session.NonceHash...)
	s.session = &copy
	return nil
}

func (s *memorySessions) ConsumeSession(_ context.Context, id string, nonceHash []byte, applicationID, userID string, now time.Time) (*connection4ovdb.Session, error) {
	if s.session == nil || s.session.ID != id {
		return nil, connection4ovdb.ErrSessionNotFound
	}
	if s.session.ConsumedAt != nil {
		return nil, connection4ovdb.ErrSessionConsumed
	}
	if !now.Before(s.session.ExpiresAt) {
		return nil, connection4ovdb.ErrSessionExpired
	}
	if !connection4ovdb.NonceHashMatches(s.session.NonceHash, nonceHash) {
		return nil, connection4ovdb.ErrSessionNonce
	}
	if s.session.ApplicationID != applicationID || s.session.UserID != userID {
		return nil, connection4ovdb.ErrSessionIdentity
	}
	s.session.ConsumedAt = &now
	copy := *s.session
	return &copy, nil
}

func TestServiceRejectsMismatchedIdentityWithoutConsumingSession(t *testing.T) {
	service, sessions, _ := newTestService(t, new(fakeVerifier), new(fakeOnboarder))
	started := startTestSession(t, service)
	_, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "other-user", State: started.State,
		OAuthCode: "oauth-code", InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if !errors.Is(err, connection4ovdb.ErrSessionIdentity) {
		t.Fatalf("expected identity mismatch, got %v", err)
	}
	if sessions.session.ConsumedAt != nil {
		t.Fatal("identity mismatch must not consume the legitimate user's session")
	}
}

func TestServiceRejectsIncompleteCallbackWithoutConsumingSession(t *testing.T) {
	service, sessions, _ := newTestService(t, new(fakeVerifier), new(fakeOnboarder))
	started := startTestSession(t, service)
	_, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: started.State,
		InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err == nil {
		t.Fatal("expected incomplete callback to fail")
	}
	if sessions.session.ConsumedAt != nil {
		t.Fatal("incomplete callback must not consume the retryable connection session")
	}
}

type memoryConnections struct{ puts []*connection4ovdb.Connection }

func (s *memoryConnections) GetConnection(_ context.Context, id string) (*connection4ovdb.Connection, error) {
	for i := len(s.puts) - 1; i >= 0; i-- {
		if s.puts[i].ID == id {
			copy := *s.puts[i]
			copy.SpaceIDs = append([]string(nil), s.puts[i].SpaceIDs...)
			return &copy, nil
		}
	}
	return nil, connection4ovdb.ErrConnectionNotFound
}

func (s *memoryConnections) GetConnectionForSpace(_ context.Context, applicationID, spaceID string) (*connection4ovdb.Connection, error) {
	for i := len(s.puts) - 1; i >= 0; i-- {
		connection := s.puts[i]
		if connection.ApplicationID == applicationID && containsString(connection.SpaceIDs, spaceID) {
			copy := *connection
			copy.SpaceIDs = append([]string(nil), connection.SpaceIDs...)
			return &copy, nil
		}
	}
	return nil, connection4ovdb.ErrConnectionNotFound
}

func (s *memoryConnections) EnsureConnection(ctx context.Context, candidate *connection4ovdb.Connection) (*connection4ovdb.Connection, bool, error) {
	existing, err := s.GetConnection(ctx, candidate.ID)
	if errors.Is(err, connection4ovdb.ErrConnectionNotFound) {
		if putErr := s.PutConnection(ctx, candidate); putErr != nil {
			return nil, false, putErr
		}
		created, getErr := s.GetConnection(ctx, candidate.ID)
		return created, true, getErr
	}
	if err != nil {
		return nil, false, err
	}
	if existing.ApplicationID != candidate.ApplicationID || existing.RepositoryID != candidate.RepositoryID || existing.Branch != candidate.Branch {
		return nil, false, errors.New("stable repository identity conflict")
	}
	for _, spaceID := range candidate.SpaceIDs {
		if !containsString(existing.SpaceIDs, spaceID) {
			existing.SpaceIDs = append(existing.SpaceIDs, spaceID)
		}
	}
	existing.InstallationID = candidate.InstallationID
	existing.Owner = candidate.Owner
	existing.Name = candidate.Name
	existing.UpdatedAt = candidate.UpdatedAt
	if err = s.PutConnection(ctx, existing); err != nil {
		return nil, false, err
	}
	return existing, false, nil
}

func (s *memoryConnections) UpdateConnection(ctx context.Context, id string, update func(connection *connection4ovdb.Connection) error) (*connection4ovdb.Connection, error) {
	connection, err := s.GetConnection(ctx, id)
	if err != nil {
		return nil, err
	}
	if err = update(connection); err != nil {
		return nil, err
	}
	if err = s.PutConnection(ctx, connection); err != nil {
		return nil, err
	}
	return connection, nil
}

func (s *memoryConnections) PutConnection(_ context.Context, connection *connection4ovdb.Connection) error {
	copy := *connection
	copy.SpaceIDs = append([]string(nil), connection.SpaceIDs...)
	s.puts = append(s.puts, &copy)
	return nil
}

type fakeVerifier struct {
	err   error
	calls int
}

type resolvingVerifier struct {
	resolved     connection4ovdb.ResolvedRepository
	resolveCalls int
	verifyCalls  int
}

func (v *resolvingVerifier) ResolveSinglePrivateRepository(context.Context, string) (connection4ovdb.ResolvedRepository, error) {
	v.resolveCalls++
	return v.resolved, nil
}
func (v *resolvingVerifier) VerifyUserControlsInstallation(context.Context, string, int64, string) error {
	v.verifyCalls++
	return nil
}

func (v *fakeVerifier) VerifyUserControlsInstallation(_ context.Context, code string, installationID int64, repo string) error {
	v.calls++
	if code != "oauth-code" || installationID != 42 || repo != "octo/vault" {
		return errors.New("unexpected verification input")
	}
	return v.err
}

type fakeOnboarder struct {
	inspectCalls int
	inspectErr   error
	openCalls    int
	openErr      error
	refreshCalls int
	status       StatusResult
	statusErr    error
}

func (p *fakeOnboarder) InspectRepository(_ context.Context, installationID int64, owner, repository string) (RepositoryReceipt, error) {
	p.inspectCalls++
	if p.inspectErr != nil {
		return RepositoryReceipt{}, p.inspectErr
	}
	return RepositoryReceipt{RepositoryID: 99, Owner: "octo", Repository: "vault", DefaultBranch: "main", BaseHeadSHA: "base-sha"}, nil
}

func (p *fakeOnboarder) OpenPullRequest(_ context.Context, request OpenRequest) (OpenResult, error) {
	p.openCalls++
	if request.ExpectedRepositoryID != 99 || request.ExpectedBaseHeadSHA != "base-sha" || request.Branch == "" {
		return OpenResult{}, errors.New("missing optimistic repository receipt")
	}
	if p.openErr != nil {
		return OpenResult{}, p.openErr
	}
	return OpenResult{
		RepositoryID: 99, Owner: "octo", Repository: "vault", DefaultBranch: "main", BaseHeadSHA: "base-sha",
		Branch: "openvaultdb/onboard-session", HeadSHA: "head-sha", PRNumber: 7, PRURL: "https://github.test/octo/vault/pull/7",
	}, nil
}

func (p *fakeOnboarder) RefreshOnboarding(_ context.Context, request StatusRequest) (StatusResult, error) {
	p.refreshCalls++
	if request.ExpectedRepositoryID != 99 || request.Branch == "" {
		return StatusResult{}, errors.New("missing durable reconciliation identity")
	}
	return p.status, p.statusErr
}

func newTestService(t *testing.T, verifier *fakeVerifier, provider *fakeOnboarder) (*Service, *memorySessions, *memoryConnections) {
	t.Helper()
	sessions := new(memorySessions)
	connections := new(memoryConnections)
	service, err := NewService(sessions, connections, verifier, provider, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	service.random = bytes.NewReader(bytes.Repeat([]byte{0x5a}, 128))
	return service, sessions, connections
}

func startTestSession(t *testing.T, service *Service) StartResult {
	t.Helper()
	result, err := service.Start(context.Background(), StartRequest{ApplicationID: "sneat.app", UserID: "user-1", SpaceID: "space-1"})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestNewServiceValidation(t *testing.T) {
	sessions := new(memorySessions)
	connections := new(memoryConnections)
	verifier := new(fakeVerifier)
	provider := new(fakeOnboarder)
	tests := []struct {
		name        string
		sessions    connection4ovdb.SessionStore
		connections connection4ovdb.Store
		verifier    InstallationVerifier
		provider    RepositoryOnboarder
		version     string
	}{
		{name: "sessions", connections: connections, verifier: verifier, provider: provider, version: InGitDBCLIVersion},
		{name: "connections", sessions: sessions, verifier: verifier, provider: provider, version: InGitDBCLIVersion},
		{name: "verifier", sessions: sessions, connections: connections, provider: provider, version: InGitDBCLIVersion},
		{name: "provider", sessions: sessions, connections: connections, verifier: verifier, version: InGitDBCLIVersion},
		{name: "version", sessions: sessions, connections: connections, verifier: verifier, provider: provider, version: "latest"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NewService(test.sessions, test.connections, test.verifier, test.provider, test.version); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestServiceStartValidationAndRandomFailures(t *testing.T) {
	service, _, _ := newTestService(t, new(fakeVerifier), new(fakeOnboarder))
	invalid := []StartRequest{
		{UserID: "user", SpaceID: "space"},
		{ApplicationID: "sneat.app", SpaceID: "space"},
		{ApplicationID: "sneat.app", UserID: "user"},
	}
	for _, request := range invalid {
		if _, err := service.Start(context.Background(), request); err == nil {
			t.Fatalf("expected invalid request to fail: %+v", request)
		}
	}
	valid := StartRequest{ApplicationID: "sneat.app", UserID: "user", SpaceID: "space"}
	service.random = bytes.NewReader(nil)
	if _, err := service.Start(context.Background(), valid); err == nil {
		t.Fatal("expected session id entropy failure")
	}
	service.random = bytes.NewReader(make([]byte, 18))
	if _, err := service.Start(context.Background(), valid); err == nil {
		t.Fatal("expected nonce entropy failure")
	}
}

func TestParseStateValidation(t *testing.T) {
	invalid := []string{" session.nonce", "missing-separator", ".nonce", "session.", "session.nonce.extra", "!.bm9uY2U", "c2Vzc2lvbg.!"}
	for _, state := range invalid {
		if _, _, err := parseState(state); err == nil {
			t.Fatalf("expected invalid state %q to fail", state)
		}
	}
	sessionID, nonce, err := parseState("c2Vzc2lvbg.bm9uY2U")
	if err != nil || sessionID != "c2Vzc2lvbg" || nonce != "bm9uY2U" {
		t.Fatalf("unexpected parsed state: session=%q nonce=%q err=%v", sessionID, nonce, err)
	}
}

func TestServiceCompleteValidationAndProviderErrors(t *testing.T) {
	service, _, _ := newTestService(t, new(fakeVerifier), new(fakeOnboarder))
	invalid := []CompleteRequest{
		{UserID: "user-1"},
		{ApplicationID: "sneat.app", UserID: "user-1"},
		{ApplicationID: "sneat.app", UserID: "user-1", OAuthCode: "code", InstallationID: 1, Owner: "octo/team", Repository: "vault"},
		{ApplicationID: "sneat.app", UserID: "user-1", OAuthCode: "code", InstallationID: 1, Owner: "octo", Repository: "vault", State: "invalid"},
	}
	for _, request := range invalid {
		if _, err := service.Complete(context.Background(), request); err == nil {
			t.Fatalf("expected invalid callback to fail: %+v", request)
		}
	}
	provider := &fakeOnboarder{inspectErr: errors.New("repository unavailable")}
	service, _, _ = newTestService(t, new(fakeVerifier), provider)
	started := startTestSession(t, service)
	_, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code",
		InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err == nil || provider.inspectCalls != 1 || provider.openCalls != 0 {
		t.Fatalf("repository inspection failure must stop before mutation: err=%v provider=%+v", err, provider)
	}
}

func TestServiceRefreshValidationAndProviderError(t *testing.T) {
	provider := new(fakeOnboarder)
	service, _, _ := newTestService(t, new(fakeVerifier), provider)
	if _, err := service.Refresh(context.Background(), RefreshRequest{}); err == nil {
		t.Fatal("expected missing application and Space ids to fail")
	}
	if _, err := service.Refresh(context.Background(), RefreshRequest{ApplicationID: "sneat.app", SpaceID: "missing"}); !errors.Is(err, connection4ovdb.ErrConnectionNotFound) {
		t.Fatalf("expected missing Space connection, got %v", err)
	}
	started := startTestSession(t, service)
	connection, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code",
		InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err != nil {
		t.Fatal(err)
	}
	provider.statusErr = errors.New("checks unavailable")
	returned, err := service.Refresh(context.Background(), RefreshRequest{
		ApplicationID: "sneat.app", SpaceID: "space-1", ConnectionID: connection.ID,
	})
	if err == nil || returned == nil || returned.ID != connection.ID {
		t.Fatalf("provider status error must return the durable connection: connection=%+v err=%v", returned, err)
	}
}

func TestServiceStartAndCompletePersistsReceipt(t *testing.T) {
	verifier := new(fakeVerifier)
	provider := new(fakeOnboarder)
	service, sessions, connections := newTestService(t, verifier, provider)
	started := startTestSession(t, service)
	if sessions.session == nil || len(sessions.session.NonceHash) != 32 || bytes.Contains([]byte(started.State), sessions.session.NonceHash) {
		t.Fatalf("session must persist only a nonce digest: %+v", sessions.session)
	}

	connection, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code", InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err != nil {
		t.Fatal(err)
	}
	if verifier.calls != 1 || provider.inspectCalls != 1 || provider.openCalls != 1 {
		t.Fatalf("unexpected calls: verifier=%d inspect=%d open=%d", verifier.calls, provider.inspectCalls, provider.openCalls)
	}
	if len(connections.puts) != 2 || connections.puts[0].Onboarding.State != connection4ovdb.OnboardingPending {
		t.Fatalf("stable identity must be persisted before mutation: %+v", connections.puts)
	}
	if connection.Onboarding.State != connection4ovdb.OnboardingPROpen || connection.Onboarding.PRNumber != 7 || connection.CreatedByUserID != "user-1" {
		t.Fatalf("unexpected connection receipt: %+v", connection)
	}
	if _, err = service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code", InstallationID: 42, Owner: "octo", Repository: "vault",
	}); !errors.Is(err, connection4ovdb.ErrSessionConsumed) {
		t.Fatalf("replayed callback must fail as consumed, got %v", err)
	}
}

func TestServiceRejectsUnverifiedInstallationBeforeProviderMutation(t *testing.T) {
	verifier := &fakeVerifier{err: errors.New("not controlled")}
	provider := new(fakeOnboarder)
	service, _, connections := newTestService(t, verifier, provider)
	started := startTestSession(t, service)
	_, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code", InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err == nil || provider.inspectCalls != 0 || provider.openCalls != 0 || len(connections.puts) != 0 {
		t.Fatalf("unverified installation must be side-effect free: err=%v provider=%+v puts=%d", err, provider, len(connections.puts))
	}
}

func TestServiceResolverIsSoleCallbackProofAndAdminIsRechecked(t *testing.T) {
	verifier := &resolvingVerifier{resolved: connection4ovdb.ResolvedRepository{InstallationID: 42, RepositoryID: 99, Owner: "octo", Name: "vault"}}
	provider := new(fakeOnboarder)
	service, _, _ := newTestService(t, &fakeVerifier{}, provider)
	service.verifier = verifier
	adminCalls := 0
	service.AuthorizeSpaceAdmin = func(context.Context, string, string) error { adminCalls++; return nil }
	started := startTestSession(t, service)
	if _, err := service.Complete(context.Background(), CompleteRequest{ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code"}); err != nil {
		t.Fatal(err)
	}
	if verifier.resolveCalls != 1 || verifier.verifyCalls != 0 || adminCalls != 1 || provider.openCalls != 1 {
		t.Fatalf("callback proof/admin sequence wrong: resolve=%d verify=%d admin=%d open=%d", verifier.resolveCalls, verifier.verifyCalls, adminCalls, provider.openCalls)
	}
}

func TestServiceRefreshPersistsDisconnectedRepository(t *testing.T) {
	provider := &fakeOnboarder{statusErr: ErrRepositoryDisconnected}
	service, _, connections := newTestService(t, new(fakeVerifier), provider)
	started := startTestSession(t, service)
	connection, err := service.Complete(context.Background(), CompleteRequest{ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code", InstallationID: 42, Owner: "octo", Repository: "vault"})
	if err != nil {
		t.Fatal(err)
	}
	refreshed, err := service.Refresh(context.Background(), RefreshRequest{ApplicationID: "sneat.app", SpaceID: "space-1", ConnectionID: connection.ID})
	if !errors.Is(err, ErrRepositoryDisconnected) || refreshed == nil || refreshed.Onboarding.State != connection4ovdb.OnboardingDisconnected {
		t.Fatalf("disconnected state not persisted: connection=%+v err=%v", refreshed, err)
	}
	if len(connections.puts) < 3 {
		t.Fatalf("expected durable disconnected update: %d writes", len(connections.puts))
	}
}

func TestServiceReusesRepositoryConnectionForSecondSpace(t *testing.T) {
	provider := new(fakeOnboarder)
	service, _, connections := newTestService(t, new(fakeVerifier), provider)
	first := startTestSession(t, service)
	connection, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: first.State, OAuthCode: "oauth-code",
		InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Start(context.Background(), StartRequest{ApplicationID: "sneat.app", UserID: "user-1", SpaceID: "space-2"})
	if err != nil {
		t.Fatal(err)
	}
	reused, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: second.State, OAuthCode: "oauth-code",
		InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err != nil {
		t.Fatal(err)
	}
	if reused.ID != connection.ID || len(reused.SpaceIDs) != 2 || !containsString(reused.SpaceIDs, "space-1") || !containsString(reused.SpaceIDs, "space-2") {
		t.Fatalf("repository connection was not reused for both Spaces: %+v", reused)
	}
	if provider.openCalls != 1 {
		t.Fatalf("second Space opened a duplicate onboarding pull request: calls=%d", provider.openCalls)
	}
	if len(connections.puts) != 3 {
		t.Fatalf("unexpected durable writes: %d", len(connections.puts))
	}
}

func TestServicePersistsFailedStateAfterProviderFailure(t *testing.T) {
	provider := &fakeOnboarder{openErr: ErrDefaultBranchMoved}
	service, _, connections := newTestService(t, new(fakeVerifier), provider)
	started := startTestSession(t, service)
	connection, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code", InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if !errors.Is(err, ErrDefaultBranchMoved) {
		t.Fatalf("expected provider error, got %v", err)
	}
	if connection == nil || connection.Onboarding.State != connection4ovdb.OnboardingFailed || len(connections.puts) != 2 {
		t.Fatalf("provider failure must be durable: connection=%+v puts=%+v", connection, connections.puts)
	}
}

func TestServiceRetriesFailedOnboardingWithoutCreatingSecondConnection(t *testing.T) {
	provider := &fakeOnboarder{openErr: errors.New("temporary pull-request failure")}
	service, _, _ := newTestService(t, new(fakeVerifier), provider)
	first := startTestSession(t, service)
	failed, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: first.State, OAuthCode: "oauth-code",
		InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err == nil || failed == nil || failed.Onboarding.State != connection4ovdb.OnboardingFailed {
		t.Fatalf("first onboarding did not fail durably: connection=%+v err=%v", failed, err)
	}
	provider.openErr = nil
	second := startTestSession(t, service)
	retried, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: second.State, OAuthCode: "oauth-code",
		InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err != nil {
		t.Fatal(err)
	}
	if retried.ID != failed.ID || retried.Onboarding.State != connection4ovdb.OnboardingPROpen || provider.openCalls != 2 {
		t.Fatalf("failed onboarding was not retried in place: failed=%+v retried=%+v calls=%d", failed, retried, provider.openCalls)
	}
}

func TestServiceRefreshRecoversAndPersistsPullRequestReceipt(t *testing.T) {
	provider := new(fakeOnboarder)
	service, _, connections := newTestService(t, new(fakeVerifier), provider)
	started := startTestSession(t, service)
	_, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code",
		InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Model the receipt-write failure window by retaining only the pending
	// pre-mutation record. Refresh must recover the provider receipt by the
	// deterministic branch and persist it without replaying OAuth.
	connections.puts = connections.puts[:1]
	provider.status = StatusResult{
		State: connection4ovdb.OnboardingReadyToMerge, DefaultHeadSHA: "base-sha",
		PRNumber: 7, PRURL: "https://github.test/octo/vault/pull/7", PRHeadSHA: "head-sha",
		CheckConclusion: connection4ovdb.CheckSuccess, CheckedHeadSHA: "head-sha",
	}
	refreshed, err := service.Refresh(context.Background(), RefreshRequest{
		ApplicationID: "sneat.app", SpaceID: "space-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if provider.refreshCalls != 1 || refreshed.Onboarding.State != connection4ovdb.OnboardingReadyToMerge || refreshed.Onboarding.PRNumber != 7 {
		t.Fatalf("unexpected recovered receipt: %+v", refreshed.Onboarding)
	}
	if len(connections.puts) != 2 || connections.puts[1].Onboarding.PRHeadSHA != "head-sha" {
		t.Fatalf("recovered receipt was not durable: %+v", connections.puts)
	}
}

func TestServiceRefreshRejectsConnectionFromAnotherSpaceBeforeProviderRead(t *testing.T) {
	provider := new(fakeOnboarder)
	service, _, _ := newTestService(t, new(fakeVerifier), provider)
	started := startTestSession(t, service)
	connection, err := service.Complete(context.Background(), CompleteRequest{
		ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code",
		InstallationID: 42, Owner: "octo", Repository: "vault",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Refresh(context.Background(), RefreshRequest{
		ApplicationID: "sneat.app", SpaceID: "other-space", ConnectionID: connection.ID,
	})
	if err == nil {
		t.Fatal("expected cross-Space connection access to fail")
	}
	if provider.refreshCalls != 0 {
		t.Fatal("cross-Space request must fail before provider access")
	}
}
