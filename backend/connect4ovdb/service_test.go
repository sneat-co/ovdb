package connect4ovdb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/autosave4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/internal/faultdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

var baseTime = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

type fakeMembership struct {
	mu      sync.Mutex
	admins  map[string]map[string]bool
	members map[string]map[string]bool
	err     error
}

func newFakeMembership() *fakeMembership {
	return &fakeMembership{
		admins:  make(map[string]map[string]bool),
		members: make(map[string]map[string]bool),
	}
}

func (m *fakeMembership) setAdmin(spaceID, userID string, v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.admins[spaceID] == nil {
		m.admins[spaceID] = make(map[string]bool)
	}
	m.admins[spaceID][userID] = v
	if v {
		if m.members[spaceID] == nil {
			m.members[spaceID] = make(map[string]bool)
		}
		m.members[spaceID][userID] = true
	}
}

func (m *fakeMembership) setMember(spaceID, userID string, v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.members[spaceID] == nil {
		m.members[spaceID] = make(map[string]bool)
	}
	m.members[spaceID][userID] = v
}

func (m *fakeMembership) IsSpaceAdmin(_ context.Context, _ dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	return m.admins[string(spaceID)][userID], nil
}

func (m *fakeMembership) IsSpaceMember(_ context.Context, _ dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	return m.members[string(spaceID)][userID], nil
}

type fakeGitHubClient struct {
	authz token4ovdb.UserAuthorization
	err   error
	calls int
}

func (g *fakeGitHubClient) InspectUserAuthorization(_ context.Context, _ string) (token4ovdb.UserAuthorization, error) {
	g.calls++
	if g.err != nil {
		return token4ovdb.UserAuthorization{}, g.err
	}
	return g.authz, nil
}

type fakeSaver struct {
	started []string
	err     error
}

func (s *fakeSaver) StartSaving(_ context.Context, spaceID string) error {
	s.started = append(s.started, spaceID)
	return s.err
}

type fakeQueue struct {
	mu     sync.Mutex
	tasks  []autosave4ovdb.Task
	delays []time.Duration
	err    error
}

func (q *fakeQueue) Enqueue(_ context.Context, task autosave4ovdb.Task, delay time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return q.err
	}
	q.tasks = append(q.tasks, task)
	q.delays = append(q.delays, delay)
	return nil
}

func (q *fakeQueue) reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tasks = nil
	q.delays = nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("entropy unavailable") }

type nthErrReader struct {
	failOn int
	reads  int
}

func (r *nthErrReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == r.failOn {
		return 0, errors.New("entropy failed")
	}
	for i := range p {
		p[i] = byte(i + r.reads)
	}
	return len(p), nil
}

func seedSpace(t *testing.T, db dal.DB, spaceID string, spaceType coretypes.SpaceType) {
	t.Helper()
	entry := dbo4spaceus.NewSpaceEntry(coretypes.SpaceID(spaceID))
	entry.Data.Type = spaceType
	entry.Data.Status = dbmodels.StatusActive
	entry.Data.Title = "Test Space"
	entry.Data.UserIDs = []string{"admin1"}
	entry.Data.CreatedAt = baseTime
	entry.Data.CreatedBy = "admin1"
	entry.Data.UpdatedAt = baseTime
	entry.Data.UpdatedBy = "admin1"
	entry.Data.Version = 1
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, entry.Record)
	}); err != nil {
		t.Fatalf("seedSpace: %v", err)
	}
}

func seedPending(t *testing.T, db dal.DB, spaceID, path string) {
	t.Helper()
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, record.NewRecordWithData(autosave4ovdb.PendingKey(spaceID, path), &autosave4ovdb.PendingRecord{
			Path: path, Version: "v1", ChangedAt: baseTime,
		}))
	}); err != nil {
		t.Fatalf("seedPending: %v", err)
	}
}

func seedGrant(t *testing.T, db dal.DB, spaceID string, g dbo4ovdb.GitHubGrantDbo) {
	t.Helper()
	if g.CreatedAt.IsZero() {
		g.CreatedAt = baseTime
		g.CreatedBy = "admin1"
	}
	entry := dal4ovdb.NewGitHubGrantEntryWithData(coretypes.SpaceID(spaceID), &g)
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, entry.Record)
	}); err != nil {
		t.Fatalf("seedGrant: %v", err)
	}
}

func newTestEnv(t *testing.T) (dal.DB, *fakeMembership, *fakeGitHubClient, *fakeSaver, *fakeQueue, *Service, *time.Time) {
	t.Helper()
	db := sneatcoretesting.NewInMemoryTestDB()
	mem := newFakeMembership()
	mem.setAdmin("fam1", "admin1", true)
	mem.setMember("fam1", "member1", true)
	seedSpace(t, db, "fam1", coretypes.SpaceTypeFamily)

	store, err := NewDALStore(func(context.Context) (dal.DB, error) { return db, nil }, mem)
	if err != nil {
		t.Fatal(err)
	}
	gh := &fakeGitHubClient{}
	saver := &fakeSaver{}
	q := &fakeQueue{}
	now := baseTime
	svc, err := NewService(Config{
		Store:         store,
		GitHub:        gh,
		Saver:         saver,
		Queue:         q,
		OAuthClientID: "Iv1.testclient",
		InstallURL:    "https://github.com/apps/sneat-app/installations/new",
		Clock:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return db, mem, gh, saver, q, svc, &now
}

func extractState(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse url %q: %v", rawURL, err)
	}
	state := u.Query().Get("state")
	if state == "" {
		t.Fatalf("no state in %q", rawURL)
	}
	return state
}

func assertReason(t *testing.T, err error, want Reason) {
	t.Helper()
	var re *ReasonError
	if !errors.As(err, &re) {
		t.Fatalf("expected *ReasonError(%s), got %T: %v", want, err, err)
	}
	if re.Reason != want {
		t.Fatalf("reason = %q, want %q (err=%v)", re.Reason, want, err)
	}
}

func TestConstructorsAndReasonError(t *testing.T) {
	if _, err := NewDALStore(nil, newFakeMembership()); err == nil {
		t.Error("NewDALStore accepted nil getDB")
	}
	if _, err := NewDALStore(func(context.Context) (dal.DB, error) { return nil, nil }, nil); err == nil {
		t.Error("NewDALStore accepted nil membership")
	}

	db := sneatcoretesting.NewInMemoryTestDB()
	store, _ := NewDALStore(func(context.Context) (dal.DB, error) { return db, nil }, newFakeMembership())
	validCfg := Config{
		Store:         store,
		GitHub:        &fakeGitHubClient{},
		Saver:         &fakeSaver{},
		Queue:         &fakeQueue{},
		OAuthClientID: "cid",
	}
	for name, mutate := range map[string]func(*Config){
		"nil store":  func(c *Config) { c.Store = nil },
		"nil github": func(c *Config) { c.GitHub = nil },
		"nil saver":  func(c *Config) { c.Saver = nil },
		"nil queue":  func(c *Config) { c.Queue = nil },
		"empty cid":  func(c *Config) { c.OAuthClientID = "  " },
	} {
		cfg := validCfg
		mutate(&cfg)
		if _, err := NewService(cfg); err == nil {
			t.Errorf("NewService accepted %s", name)
		}
	}
	if svc, err := NewService(validCfg); err != nil || svc.authorizeURL != DefaultGitHubAuthorizeURL {
		t.Fatalf("NewService defaults: (%+v, %v)", svc, err)
	}
	if got := (&ReasonError{Reason: ReasonUnknown}).Error(); got != "unknown" {
		t.Errorf("ReasonError without message = %q", got)
	}
	if got := (&ReasonError{Reason: ReasonUnknown, Message: "msg"}).Error(); got != "msg" {
		t.Errorf("ReasonError with message = %q", got)
	}
}

func TestHappyPathFirstInstallAndExistingInstall(t *testing.T) {
	db, _, gh, saver, q, svc, now := newTestEnv(t)
	ctx := context.Background()

	// 1. Start -> authorizeURL has client_id and state, NO redirect_uri.
	started, err := svc.Start(ctx, "admin1", "fam1")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	u, err := url.Parse(started.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "github.com" || u.Path != "/login/oauth/authorize" {
		t.Fatalf("unexpected authorizeURL: %s", started.AuthorizeURL)
	}
	if u.Query().Get("client_id") != "Iv1.testclient" || u.Query().Get("state") == "" || u.Query().Has("redirect_uri") {
		t.Fatalf("unexpected authorizeURL query: %s", started.AuthorizeURL)
	}

	// Verify raw nonce is NOT stored in Firestore; only hash is stored.
	state := extractState(t, started.AuthorizeURL)
	sessID, rawNonce, _ := strings.Cut(state, ".")
	storedSess := new(Session)
	if err := db.Get(ctx, record.NewRecordWithData(sessionKey(sessID), storedSess)); err != nil {
		t.Fatalf("stored session missing: %v", err)
	}
	if len(storedSess.NonceHash) != 32 || strings.Contains(string(storedSess.NonceHash), rawNonce) {
		t.Fatalf("unexpected stored nonce hash")
	}
	// Start must queue abandoned-session cleanup at 2h5m.
	if len(q.tasks) != 1 || q.tasks[0].Session != sessID || q.tasks[0].SpaceID != "" || q.delays[0] != 2*time.Hour+5*time.Minute {
		t.Fatalf("start cleanup queue = (%+v, %+v)", q.tasks, q.delays)
	}

	// 2. First install: user has NO installations yet.
	gh.authz = token4ovdb.UserAuthorization{GitHubUserID: 7001}
	completed, err := svc.Complete(ctx, "admin1", CompleteRequest{State: state, Code: "code-1"})
	if err != nil {
		t.Fatalf("Complete (first install): %v", err)
	}
	if completed.SpaceID != "fam1" || completed.SpaceType != "family" || completed.SessionID != sessID {
		t.Fatalf("CompleteResult = %+v", completed)
	}
	// Complete must queue a second cleanup task at 1h1m.
	if len(q.tasks) != 2 || q.tasks[1].Session != sessID || q.delays[1] != time.Hour+time.Minute {
		t.Fatalf("complete cleanup queue = (%+v, %+v)", q.tasks, q.delays)
	}

	// 3. RepoChoices returns installURL with target_id (not suggested_target_id) and a NEW state, reason=no_repository, empty manageLinks.
	choices, err := svc.RepoChoices(ctx, "admin1", "fam1", completed.SessionID)
	if err != nil {
		t.Fatalf("RepoChoices (no install): %v", err)
	}
	if choices.Reason != ReasonNoRepository || len(choices.Choices) != 0 || len(choices.ManageLinks) != 0 {
		t.Fatalf("choices = %+v", choices)
	}
	iu, err := url.Parse(choices.InstallURL)
	if err != nil {
		t.Fatalf("parse installURL: %v", err)
	}
	if iu.Path != "/apps/sneat-app/installations/new/permissions" || iu.Query().Get("target_id") != "7001" || iu.Query().Has("suggested_target_id") {
		t.Fatalf("unexpected installURL: %s", choices.InstallURL)
	}
	state2 := iu.Query().Get("state")
	if state2 == "" || state2 == state {
		t.Fatalf("installURL must use a NEW state, got %q", state2)
	}

	// 4. User installs App on GitHub, returns with state2 and now has 2 installations (User + Org).
	*now = now.Add(5 * time.Minute)
	gh.authz = token4ovdb.UserAuthorization{
		GitHubUserID: 7001,
		Installations: []token4ovdb.UserInstallation{
			{ID: 11, AccountLogin: "alice", AccountType: "User"},
			{ID: 22, AccountLogin: "acme", AccountType: "Organization"},
			{ID: 0, AccountLogin: "ignored"},
			{ID: 33, AccountLogin: "bob", AccountType: ""},
		},
		Repositories: []token4ovdb.UserRepository{
			{InstallationID: 11, ID: 101, FullName: "alice/family-vault", DefaultBranch: "", OwnerID: 7001, Private: true, Archived: false, Admin: true},
			{InstallationID: 11, ID: 101, FullName: "alice/family-vault", DefaultBranch: "", OwnerID: 7001, Private: true, Archived: false, Admin: true}, // duplicate
			{InstallationID: 11, ID: 102, FullName: "alice/public-repo", DefaultBranch: "main", OwnerID: 7001, Private: false, Archived: false, Admin: true},
			{InstallationID: 11, ID: 103, FullName: "alice/archived-repo", DefaultBranch: "main", OwnerID: 7001, Private: true, Archived: true, Admin: true},
			{InstallationID: 22, ID: 104, FullName: "acme/readonly-repo", DefaultBranch: "main", OwnerID: 8001, Private: true, Archived: false, Admin: false},
			{InstallationID: 22, ID: 105, FullName: "acme/Beta", DefaultBranch: "trunk", OwnerID: 8001, Private: true, Archived: false, Admin: true},
			{InstallationID: 22, ID: 0, FullName: "acme/bad", OwnerID: 8001, Private: true, Admin: true},
		},
	}
	completed2, err := svc.Complete(ctx, "admin1", CompleteRequest{State: state2, Code: "code-2"})
	if err != nil {
		t.Fatalf("Complete (installed): %v", err)
	}

	// 5. RepoChoices now offers ONLY private, non-archived, admin repos; NO installURL; manageLinks for each installation.
	choices2, err := svc.RepoChoices(ctx, "admin1", "fam1", completed2.SessionID)
	if err != nil {
		t.Fatalf("RepoChoices (installed): %v", err)
	}
	if choices2.InstallURL != "" {
		t.Fatalf("installURL MUST be empty when an installation exists: %q", choices2.InstallURL)
	}
	if choices2.Reason != "" {
		t.Fatalf("expected empty reason, got %q", choices2.Reason)
	}
	if len(choices2.Choices) != 2 || choices2.Choices[0].RepositoryID != "105" || choices2.Choices[1].RepositoryID != "101" {
		t.Fatalf("choices = %+v", choices2.Choices)
	}
	if len(choices2.ManageLinks) != 3 ||
		choices2.ManageLinks[0].URL != "https://github.com/settings/installations/11" ||
		choices2.ManageLinks[1].URL != "https://github.com/organizations/acme/settings/installations/22" ||
		choices2.ManageLinks[2].URL != "https://github.com/settings/installations/33" {
		t.Fatalf("manageLinks = %+v", choices2.ManageLinks)
	}

	// 6. Choose empty repo (DefaultBranch "" -> "main"). First StartSaving fails -> retry with same repo succeeds!
	saver.err = errors.New("tasks down")
	_, err = svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: completed2.SessionID, RepositoryID: "101"})
	assertReason(t, err, ReasonUnknown)

	// Choosing a repo must immediately clear Candidates, Installations, GitHubUserID, and SawPublicRepo in the same transaction.
	chosenSess := new(Session)
	if err := db.Get(ctx, record.NewRecordWithData(sessionKey(completed2.SessionID), chosenSess)); err != nil {
		t.Fatalf("get chosen session: %v", err)
	}
	if chosenSess.ChosenAt == nil || chosenSess.ChosenRepositoryID != 101 ||
		len(chosenSess.Candidates) != 0 || len(chosenSess.Installations) != 0 ||
		chosenSess.GitHubUserID != 0 || chosenSess.SawPublicRepo {
		t.Fatalf("chosen session retained sensitive lists: %+v", chosenSess)
	}

	// Choosing a DIFFERENT repo on the already-used session fails with session_expired.
	_, err = svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: completed2.SessionID, RepositoryID: "105"})
	assertReason(t, err, ReasonSessionExpired)

	// Retry with the SAME repo succeeds once StartSaving recovers and starts saving again!
	saver.err = nil
	startedBefore := len(saver.started)
	status, err := svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: completed2.SessionID, RepositoryID: "101"})
	if err != nil {
		t.Fatalf("repeated ChooseRepo: %v", err)
	}
	if len(saver.started) != startedBefore+1 {
		t.Fatalf("repeated ChooseRepo did not start saving again: started=%v", saver.started)
	}
	if status.State != StateFirstSave || !status.CanManage || status.Repository == nil || status.Repository.FullName != "alice/family-vault" {
		t.Fatalf("status = %+v", status)
	}
	grantEntry := dal4ovdb.NewGitHubGrantEntry("fam1")
	if err := db.Get(ctx, grantEntry.Record); err != nil {
		t.Fatal(err)
	}
	g := grantEntry.Data
	if g.InstallationID != 11 || g.RepositoryID != 101 || g.OwnerID != 7001 || g.Branch != "main" ||
		g.Status != dbo4ovdb.GitHubGrantStatusActive || !g.AutoSave || !g.LastSavedAt.IsZero() || g.LastCommit != "" || g.LastFailure != "" {
		t.Fatalf("grant = %+v", g)
	}

	// Connecting also marks the whole Space as waiting, so a lost first save is not forgotten.
	var everything autosave4ovdb.PendingRecord
	if err := db.Get(ctx, record.NewRecordWithData(autosave4ovdb.PendingKey("fam1", autosave4ovdb.WildcardPath), &everything)); err != nil ||
		everything.Path != autosave4ovdb.WildcardPath || everything.Version == "" || !status.Waiting {
		t.Fatalf("waiting marker = (%+v, %v), status = %+v", everything, err, status)
	}

	// RepoChoices on an already-chosen session fails with session_expired.
	_, err = svc.RepoChoices(ctx, "admin1", "fam1", completed2.SessionID)
	assertReason(t, err, ReasonSessionExpired)

	// Stopping saving turns autoSave off and status revoked; repeating stop is harmless.
	stopStatus, err := svc.StopSaving(ctx, "admin1", "fam1")
	if err != nil || stopStatus.State != StateOff || !stopStatus.CanManage {
		t.Fatalf("StopSaving = (%+v, %v)", stopStatus, err)
	}
	stopStatus2, err := svc.StopSaving(ctx, "admin1", "fam1")
	if err != nil || stopStatus2.State != StateOff {
		t.Fatalf("repeated StopSaving = (%+v, %v)", stopStatus2, err)
	}
}

func TestSecurityAndFailureCases(t *testing.T) {
	db, mem, gh, saver, _, svc, now := newTestEnv(t)
	ctx := context.Background()

	// Auth and validation errors across all methods.
	if _, err := svc.Start(ctx, "", "fam1"); !errors.Is(err, facade.ErrUnauthorized) {
		t.Errorf("Start unauth = %v", err)
	}
	if _, err := svc.Start(ctx, "admin1", ""); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("Start bad space = %v", err)
	}
	if _, err := svc.Start(ctx, "member1", "fam1"); !errors.Is(err, facade.ErrForbidden) {
		t.Errorf("Start non-admin = %v", err)
	}
	if _, err := svc.Complete(ctx, "", CompleteRequest{}); !errors.Is(err, facade.ErrUnauthorized) {
		t.Errorf("Complete unauth = %v", err)
	}
	if _, err := svc.Complete(ctx, "admin1", CompleteRequest{State: "bad", Code: "c"}); err == nil {
		t.Errorf("Complete bad state = nil")
	}
	if _, err := svc.Complete(ctx, "admin1", CompleteRequest{State: "YQ.Yg"}); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("Complete missing code = %v", err)
	}
	// Unknown session ID in state -> session_expired.
	if _, err := svc.Complete(ctx, "admin1", CompleteRequest{State: "YQ.Yg", Code: "c"}); err == nil {
		t.Errorf("Complete unknown state succeeded")
	} else {
		assertReason(t, err, ReasonSessionExpired)
	}
	if _, err := svc.RepoChoices(ctx, "", "fam1", "s"); !errors.Is(err, facade.ErrUnauthorized) {
		t.Errorf("RepoChoices unauth = %v", err)
	}
	if _, err := svc.RepoChoices(ctx, "admin1", "", "s"); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("RepoChoices bad space = %v", err)
	}
	if _, err := svc.RepoChoices(ctx, "admin1", "fam1", " "); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("RepoChoices blank session = %v", err)
	}
	if _, err := svc.ChooseRepo(ctx, "", ChooseRequest{}); !errors.Is(err, facade.ErrUnauthorized) {
		t.Errorf("ChooseRepo unauth = %v", err)
	}
	if _, err := svc.ChooseRepo(ctx, "admin1", ChooseRequest{}); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("ChooseRepo bad space = %v", err)
	}
	if _, err := svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1"}); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("ChooseRepo blank session = %v", err)
	}
	if _, err := svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: "s", RepositoryID: "abc"}); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("ChooseRepo bad repoID = %v", err)
	}
	if _, err := svc.StopSaving(ctx, "", "fam1"); !errors.Is(err, facade.ErrUnauthorized) {
		t.Errorf("StopSaving unauth = %v", err)
	}
	if _, err := svc.StopSaving(ctx, "admin1", ""); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("StopSaving bad space = %v", err)
	}
	if _, err := svc.StopSaving(ctx, "member1", "fam1"); !errors.Is(err, facade.ErrForbidden) {
		t.Errorf("StopSaving non-admin = %v", err)
	}
	// StopSaving when no grant exists is harmless.
	if st, err := svc.StopSaving(ctx, "admin1", "fam1"); err != nil || st.State != StateOff {
		t.Errorf("StopSaving missing grant = (%+v, %v)", st, err)
	}
	if _, err := svc.Status(ctx, "", "fam1"); !errors.Is(err, facade.ErrUnauthorized) {
		t.Errorf("Status unauth = %v", err)
	}
	if _, err := svc.Status(ctx, "admin1", ""); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("Status bad space = %v", err)
	}

	// Complete: setupAction "request" -> approval_pending (even with empty code).
	sReq, _ := svc.Start(ctx, "admin1", "fam1")
	_, err := svc.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, sReq.AuthorizeURL), SetupAction: "request"})
	assertReason(t, err, ReasonApprovalPending)

	// State used twice -> session_expired.
	_, err = svc.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, sReq.AuthorizeURL), Code: "c"})
	assertReason(t, err, ReasonSessionExpired)

	// Other user at Complete -> different_account (and does NOT burn the session).
	sOther, _ := svc.Start(ctx, "admin1", "fam1")
	stateOther := extractState(t, sOther.AuthorizeURL)
	_, err = svc.Complete(ctx, "other-user", CompleteRequest{State: stateOther, Code: "c"})
	assertReason(t, err, ReasonDifferentAccount)

	// Expired state at Complete -> session_expired.
	*now = now.Add(time.Hour)
	_, err = svc.Complete(ctx, "admin1", CompleteRequest{State: stateOther, Code: "c"})
	assertReason(t, err, ReasonSessionExpired)

	// No longer admin at Complete -> ErrForbidden.
	sDemote, _ := svc.Start(ctx, "admin1", "fam1")
	mem.setAdmin("fam1", "admin1", false)
	_, err = svc.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, sDemote.AuthorizeURL), Code: "c"})
	if !errors.Is(err, facade.ErrForbidden) {
		t.Fatalf("demoted admin at Complete = %v, want ErrForbidden", err)
	}
	mem.setAdmin("fam1", "admin1", true)

	// GitHub errors at Complete: rate limit -> github_busy, OAuth rejected -> session_expired, generic -> unknown.
	for _, tc := range []struct {
		ghErr error
		want  Reason
	}{
		{token4ovdb.ErrGitHubRateLimited, ReasonGitHubBusy},
		{token4ovdb.ErrInstallationNotControlled, ReasonSessionExpired},
		{errors.New("502"), ReasonUnknown},
	} {
		st, _ := svc.Start(ctx, "admin1", "fam1")
		gh.err = tc.ghErr
		_, err := svc.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, st.AuthorizeURL), Code: "c"})
		assertReason(t, err, tc.want)
	}
	gh.err = nil

	// Only public repos -> reason=only_public.
	stPub, _ := svc.Start(ctx, "admin1", "fam1")
	gh.authz = token4ovdb.UserAuthorization{
		GitHubUserID:  7001,
		Installations: []token4ovdb.UserInstallation{{ID: 1, AccountLogin: "alice", AccountType: "User"}},
		Repositories: []token4ovdb.UserRepository{
			{InstallationID: 1, ID: 55, FullName: "alice/pub", Private: false, Admin: true, OwnerID: 7001},
		},
	}
	compPub, err := svc.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, stPub.AuthorizeURL), Code: "c"})
	if err != nil {
		t.Fatal(err)
	}
	chPub, err := svc.RepoChoices(ctx, "admin1", "fam1", compPub.SessionID)
	if err != nil || chPub.Reason != ReasonOnlyPublic || len(chPub.Choices) != 0 {
		t.Fatalf("only_public choices = (%+v, %v)", chPub, err)
	}

	// RepoChoices & ChooseRepo edge cases: not found (admin vs stranger), wrong space, other user, demoted admin,
	// incomplete session, expired session, candidate not in list.
	_, err = svc.RepoChoices(ctx, "stranger", "fam1", "missing")
	if !errors.Is(err, facade.ErrForbidden) {
		t.Errorf("RepoChoices stranger missing = %v", err)
	}
	_, err = svc.RepoChoices(ctx, "admin1", "fam1", "missing")
	assertReason(t, err, ReasonSessionExpired)
	_, err = svc.ChooseRepo(ctx, "stranger", ChooseRequest{SpaceID: "fam1", SessionID: "missing", RepositoryID: "1"})
	if !errors.Is(err, facade.ErrForbidden) {
		t.Errorf("ChooseRepo stranger missing = %v", err)
	}
	_, err = svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: "missing", RepositoryID: "1"})
	assertReason(t, err, ReasonSessionExpired)

	// Session bound to fam1 queried/chosen for fam2.
	mem.setAdmin("fam2", "admin1", true)
	_, err = svc.RepoChoices(ctx, "stranger", "fam2", compPub.SessionID)
	if !errors.Is(err, facade.ErrForbidden) {
		t.Errorf("RepoChoices wrong space stranger = %v", err)
	}
	_, err = svc.RepoChoices(ctx, "admin1", "fam2", compPub.SessionID)
	assertReason(t, err, ReasonSessionExpired)
	_, err = svc.ChooseRepo(ctx, "stranger", ChooseRequest{SpaceID: "fam2", SessionID: compPub.SessionID, RepositoryID: "55"})
	if !errors.Is(err, facade.ErrForbidden) {
		t.Errorf("ChooseRepo wrong space stranger = %v", err)
	}
	_, err = svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam2", SessionID: compPub.SessionID, RepositoryID: "55"})
	assertReason(t, err, ReasonSessionExpired)

	// Wrong user on RepoChoices and ChooseRepo -> different_account.
	_, err = svc.RepoChoices(ctx, "other-user", "fam1", compPub.SessionID)
	assertReason(t, err, ReasonDifferentAccount)
	_, err = svc.ChooseRepo(ctx, "other-user", ChooseRequest{SpaceID: "fam1", SessionID: compPub.SessionID, RepositoryID: "55"})
	assertReason(t, err, ReasonDifferentAccount)

	// Demoted admin on RepoChoices and ChooseRepo -> ErrForbidden.
	mem.setAdmin("fam1", "admin1", false)
	_, err = svc.RepoChoices(ctx, "admin1", "fam1", compPub.SessionID)
	if !errors.Is(err, facade.ErrForbidden) {
		t.Errorf("RepoChoices demoted = %v", err)
	}
	_, err = svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: compPub.SessionID, RepositoryID: "55"})
	if !errors.Is(err, facade.ErrForbidden) {
		t.Errorf("ChooseRepo demoted = %v", err)
	}
	mem.setAdmin("fam1", "admin1", true)

	// Incomplete session (started, not completed) -> session_expired.
	stInc, _ := svc.Start(ctx, "admin1", "fam1")
	incID, _, _ := strings.Cut(extractState(t, stInc.AuthorizeURL), ".")
	_, err = svc.RepoChoices(ctx, "admin1", "fam1", incID)
	assertReason(t, err, ReasonSessionExpired)
	_, err = svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: incID, RepositoryID: "1"})
	assertReason(t, err, ReasonSessionExpired)

	// Candidate not in list -> no_access.
	_, err = svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: compPub.SessionID, RepositoryID: "9999"})
	assertReason(t, err, ReasonNoAccess)

	// Expired completed session -> session_expired.
	*now = now.Add(2 * time.Hour)
	_, err = svc.RepoChoices(ctx, "admin1", "fam1", compPub.SessionID)
	assertReason(t, err, ReasonSessionExpired)
	_, err = svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: compPub.SessionID, RepositoryID: "55"})
	assertReason(t, err, ReasonSessionExpired)

	// Repeated ChooseRepo after grant was stopped, changed, or deleted answers session_expired.
	stRe, _ := svc.Start(ctx, "admin1", "fam1")
	gh.authz = token4ovdb.UserAuthorization{
		GitHubUserID:  7001,
		Installations: []token4ovdb.UserInstallation{{ID: 1, AccountLogin: "alice", AccountType: "User"}},
		Repositories: []token4ovdb.UserRepository{
			{InstallationID: 1, ID: 777, FullName: "alice/vault", DefaultBranch: "develop", OwnerID: 7001, Private: true, Admin: true},
		},
	}
	compRe, _ := svc.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, stRe.AuthorizeURL), Code: "c"})
	if _, err := svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: compRe.SessionID, RepositoryID: "777"}); err != nil {
		t.Fatal(err)
	}
	// Grant stopped -> session_expired.
	if _, err := svc.StopSaving(ctx, "admin1", "fam1"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: compRe.SessionID, RepositoryID: "777"}); err == nil {
		t.Fatal("re-choose after stop succeeded, want session_expired")
	} else {
		assertReason(t, err, ReasonSessionExpired)
	}
	// Grant pointing to a different repository -> session_expired.
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/other", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusActive,
		AutoSave: true, RepositoryID: 888, OwnerID: 7001,
	})
	if _, err := svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: compRe.SessionID, RepositoryID: "777"}); err == nil {
		t.Fatal("re-choose with different grant repo succeeded, want session_expired")
	} else {
		assertReason(t, err, ReasonSessionExpired)
	}
	// Grant deleted -> session_expired.
	if err := db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Delete(ctx, dal4ovdb.NewGitHubGrantEntry("fam1").Key)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: compRe.SessionID, RepositoryID: "777"}); err == nil {
		t.Fatal("re-choose with missing grant succeeded, want session_expired")
	} else {
		assertReason(t, err, ReasonSessionExpired)
	}
	_ = saver
}

func TestStatusStatesPermissionsAndOneMinuteThrottle(t *testing.T) {
	db, _, _, _, q, svc, now := newTestEnv(t)
	ctx := context.Background()

	// Stranger is forbidden.
	if _, err := svc.Status(ctx, "stranger", "fam1"); !errors.Is(err, facade.ErrForbidden) {
		t.Fatalf("stranger status = %v, want ErrForbidden", err)
	}

	// No grant -> off; member sees canManage=false, admin sees canManage=true.
	st, err := svc.Status(ctx, "member1", "fam1")
	if err != nil || st.State != StateOff || st.CanManage || st.Waiting {
		t.Fatalf("member off status = (%+v, %v)", st, err)
	}
	st, err = svc.Status(ctx, "admin1", "fam1")
	if err != nil || st.State != StateOff || !st.CanManage {
		t.Fatalf("admin off status = (%+v, %v)", st, err)
	}

	// Revoked grant -> off.
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusRevoked, AutoSave: false,
	})
	if st, err := svc.Status(ctx, "admin1", "fam1"); err != nil || st.State != StateOff || st.Repository != nil {
		t.Fatalf("revoked status = (%+v, %v)", st, err)
	}

	// Old active grant without autoSave -> off.
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: false,
	})
	if st, err := svc.Status(ctx, "admin1", "fam1"); err != nil || st.State != StateOff {
		t.Fatalf("old active grant = (%+v, %v)", st, err)
	}

	// Old broken grant without autoSave and without final failure (RepositoryID=0) -> off.
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusBroken, LastFailure: "old message", AutoSave: false,
	})
	if st, err := svc.Status(ctx, "admin1", "fam1"); err != nil || st.State != StateOff {
		t.Fatalf("old broken grant = (%+v, %v)", st, err)
	}

	// Active with autoSave and no LastSavedAt -> first_save.
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusActive,
		AutoSave: true, RepositoryID: 42, OwnerID: 1001, UpdatedAt: *now,
	})
	if st, err := svc.Status(ctx, "member1", "fam1"); err != nil || st.State != StateFirstSave || st.CanManage || st.Repository == nil || st.Repository.URL != "https://github.com/alice/v" {
		t.Fatalf("first_save = (%+v, %v)", st, err)
	}

	// Active with LastSavedAt & LastCommit -> on, with RFC3339 and lastCommitURL.
	savedAt := baseTime.Add(-2 * time.Minute)
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusActive,
		AutoSave: true, RepositoryID: 42, OwnerID: 1001, LastSavedAt: savedAt, LastCommit: "abc123",
	})
	seedPending(t, db, "fam1", "listus/lists/l1")
	st, err = svc.Status(ctx, "admin1", "fam1")
	if err != nil || st.State != StateOn || !st.Waiting || st.LastSavedAt != savedAt.Format(time.RFC3339) ||
		st.LastCommitURL != "https://github.com/alice/v/commit/abc123" {
		t.Fatalf("on status = (%+v, %v)", st, err)
	}
	if len(q.tasks) != 1 || q.tasks[0].SpaceID != "fam1" || q.tasks[0].Full {
		t.Fatalf("expected 1 normal task enqueued when waiting, got %+v", q.tasks)
	}

	// Second call within 1 minute does NOT enqueue again.
	*now = now.Add(30 * time.Second)
	if _, err := svc.Status(ctx, "admin1", "fam1"); err != nil {
		t.Fatal(err)
	}
	if len(q.tasks) != 1 {
		t.Fatalf("expected throttle to keep queue at 1, got %d", len(q.tasks))
	}

	// After 1 minute -> enqueues again; if enqueue fails, slot is released so retry works.
	*now = now.Add(31 * time.Second)
	q.err = errors.New("queue down")
	if _, err := svc.Status(ctx, "admin1", "fam1"); err != nil {
		t.Fatalf("status must not fail when enqueue fails: %v", err)
	}
	q.err = nil
	if _, err := svc.Status(ctx, "admin1", "fam1"); err != nil {
		t.Fatal(err)
	}
	if len(q.tasks) != 2 {
		t.Fatalf("expected retry enqueue after failure, got %d", len(q.tasks))
	}

	// Broken with autoSave -> problem (with normalized reason).
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusBroken,
		LastFailure: dbo4ovdb.GitHubGrantFailureProtected, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	if st, err := svc.Status(ctx, "admin1", "fam1"); err != nil || st.State != StateProblem || st.Reason != ReasonProtected {
		t.Fatalf("problem status = (%+v, %v)", st, err)
	}

	// Broken without autoSave and final failure -> stopped (and unknown reason normalization).
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusBroken,
		LastFailure: dbo4ovdb.GitHubGrantFailureNotPrivate, AutoSave: false, RepositoryID: 42, OwnerID: 1001,
	})
	if st, err := svc.Status(ctx, "admin1", "fam1"); err != nil || st.State != StateStopped || st.Reason != ReasonNotPrivate {
		t.Fatalf("stopped status = (%+v, %v)", st, err)
	}
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusBroken,
		LastFailure: "unexpected", AutoSave: false, RepositoryID: 42, OwnerID: 1001,
	})
	if st, err := svc.Status(ctx, "admin1", "fam1"); err != nil || st.State != StateStopped || st.Reason != ReasonUnknown {
		t.Fatalf("stopped unknown reason = (%+v, %v)", st, err)
	}
}

// The status page queues the first save again only when its own task was probably lost.
func TestStatusQueuesLostFirstSave(t *testing.T) {
	db, _, _, _, q, svc, now := newTestEnv(t)
	ctx := context.Background()
	seedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusActive,
		AutoSave: true, RepositoryID: 42, OwnerID: 1001, UpdatedAt: *now,
	})
	seedPending(t, db, "fam1", autosave4ovdb.WildcardPath)
	for _, step := range []struct {
		after time.Duration
		want  int
	}{{firstSaveGrace - time.Second, 0}, {time.Second, 1}, {time.Second, 1}} {
		*now = now.Add(step.after)
		if st, err := svc.Status(ctx, "member1", "fam1"); err != nil || st.State != StateFirstSave || !st.Waiting {
			t.Fatalf("status = (%+v, %v)", st, err)
		}
		if len(q.tasks) != step.want {
			t.Fatalf("queued tasks = %+v, want %d", q.tasks, step.want)
		}
	}
}

func TestHelpersAndEdgeBranches(t *testing.T) {
	// URL builders.
	if _, err := buildAuthorizeURL("http://github.com/login/oauth/authorize", "cid", "s"); err == nil {
		t.Error("buildAuthorizeURL accepted non-https")
	}
	if _, err := buildInstallURL("", 1, "s"); err == nil {
		t.Error("buildInstallURL accepted empty")
	}
	if _, err := buildInstallURL("http://github.com/apps/sneat-app", 1, "s"); err == nil {
		t.Error("buildInstallURL accepted non-https")
	}
	for raw, wantPath := range map[string]string{
		"https://github.com/apps/sneat-app/installations/new":             "/apps/sneat-app/installations/new/permissions",
		"https://github.com/apps/sneat-app/installations/new/":            "/apps/sneat-app/installations/new/permissions",
		"https://github.com/apps/sneat-app/installations/new/permissions": "/apps/sneat-app/installations/new/permissions",
		"https://github.com/apps/sneat-app/installations/select_target":   "/apps/sneat-app/installations/new/permissions",
		"https://github.com/apps/sneat-app":                               "/apps/sneat-app/installations/new/permissions",
	} {
		got, err := buildInstallURL(raw, 42, "st")
		if err != nil {
			t.Fatalf("buildInstallURL(%q): %v", raw, err)
		}
		u, _ := url.Parse(got)
		if u.Path != wantPath || u.Query().Get("target_id") != "42" || u.Query().Has("suggested_target_id") || u.Query().Get("state") != "st" {
			t.Errorf("buildInstallURL(%q) = %q", raw, got)
		}
	}

	// parseState bad cases.
	for _, bad := range []string{" a.b ", "nodot", ".b", "a.", "a.b.c", "!!!.YQ", "YQ.!!!"} {
		if _, _, err := parseState(bad); err == nil {
			t.Errorf("parseState(%q) accepted bad state", bad)
		}
	}

	// filterCandidates caps at 500 and sorts ties by RepositoryID.
	many := make([]token4ovdb.UserRepository, MaxCandidates+10)
	for i := range many {
		many[i] = token4ovdb.UserRepository{
			InstallationID: 1, ID: int64(1000 - i), FullName: "alice/same", OwnerID: 1, Private: true, Admin: true,
		}
	}
	cands, sawPub := filterCandidates(many)
	if len(cands) != MaxCandidates || sawPub || cands[0].RepositoryID > cands[1].RepositoryID {
		t.Fatalf("filterCandidates cap/sort: len=%d sawPub=%v first=%+v second=%+v", len(cands), sawPub, cands[0], cands[1])
	}

	// Status throttle map eviction (both expired pruning and full-map oldest eviction).
	_, _, _, _, _, svc, _ := newTestEnv(t)
	t0 := baseTime
	for i := range defaultMaxStatusThrottleEntries {
		svc.lastStatusEnqueue[fmt.Sprintf("exp-%d", i)] = t0.Add(-2 * time.Minute)
	}
	if !svc.allowStatusEnqueue("fresh-1", t0) {
		t.Fatal("expected allowStatusEnqueue after expired pruning")
	}
	svc.lastStatusEnqueue = make(map[string]time.Time, defaultMaxStatusThrottleEntries)
	for i := range defaultMaxStatusThrottleEntries {
		svc.lastStatusEnqueue[fmt.Sprintf("live-%d", i)] = t0.Add(-time.Duration(i) * time.Millisecond)
	}
	if !svc.allowStatusEnqueue("fresh-2", t0) || len(svc.lastStatusEnqueue) > defaultMaxStatusThrottleEntries {
		t.Fatalf("expected oldest eviction bounded to %d, got %d", defaultMaxStatusThrottleEntries, len(svc.lastStatusEnqueue))
	}

	// Random errors and bad authorize/install URLs in Service.
	db := sneatcoretesting.NewInMemoryTestDB()
	mem := newFakeMembership()
	mem.setAdmin("fam1", "admin1", true)
	store, _ := NewDALStore(func(context.Context) (dal.DB, error) { return db, nil }, mem)

	for failOn := 1; failOn <= 2; failOn++ {
		sRand, _ := NewService(Config{
			Store: store, GitHub: &fakeGitHubClient{}, Saver: &fakeSaver{}, Queue: &fakeQueue{},
			OAuthClientID: "cid", Random: &nthErrReader{failOn: failOn},
		})
		if _, err := sRand.Start(context.Background(), "admin1", "fam1"); err == nil {
			t.Errorf("Start with failing random (%d) succeeded", failOn)
		}
	}
	sBadAuth, _ := NewService(Config{
		Store: store, GitHub: &fakeGitHubClient{}, Saver: &fakeSaver{}, Queue: &fakeQueue{},
		OAuthClientID: "cid", AuthorizeURL: "http://insecure",
	})
	if _, err := sBadAuth.Start(context.Background(), "admin1", "fam1"); err == nil {
		t.Error("Start with non-https authorizeURL succeeded")
	}

	// RepoChoices with no install URL configured and with failing random on new state.
	sBadInst, _ := NewService(Config{
		Store: store, GitHub: &fakeGitHubClient{authz: token4ovdb.UserAuthorization{GitHubUserID: 1}},
		Saver: &fakeSaver{}, Queue: &fakeQueue{}, OAuthClientID: "cid", InstallURL: "",
	})
	st, _ := sBadInst.Start(context.Background(), "admin1", "fam1")
	comp, _ := sBadInst.Complete(context.Background(), "admin1", CompleteRequest{State: extractState(t, st.AuthorizeURL), Code: "c"})
	if _, err := sBadInst.RepoChoices(context.Background(), "admin1", "fam1", comp.SessionID); err == nil {
		t.Error("RepoChoices without InstallURL succeeded")
	}
	sBadInst.random = errReader{}
	if _, err := sBadInst.RepoChoices(context.Background(), "admin1", "fam1", comp.SessionID); err == nil {
		t.Error("RepoChoices with failing random succeeded")
	}

	// Duplicate session ID in CreateSession + missing session in CompleteSession + invalid candidate repo name in ChooseRepo.
	ctx := context.Background()
	dup := &Session{ID: "dup1", Operation: SessionOperation, NonceHash: make([]byte, 32), CreatedAt: baseTime, ExpiresAt: baseTime.Add(time.Hour)}
	if err := store.CreateSession(ctx, dup); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(ctx, dup); err == nil {
		t.Error("duplicate CreateSession succeeded")
	}
	if err := store.CompleteSession(ctx, "no-such-session", baseTime, baseTime.Add(time.Hour), 1, nil, nil, false); err == nil {
		t.Error("CompleteSession on missing session succeeded")
	}
	// Candidate with invalid repo name triggers grant.Validate() error in ChooseRepo.
	badCandSess := &Session{
		ID: "badcand", UserID: "admin1", SpaceID: "fam1", Operation: SessionOperation,
		NonceHash: make([]byte, 32), CreatedAt: baseTime, ExpiresAt: baseTime.Add(time.Hour),
		CompletedAt: &baseTime,
		Candidates:  []RepoCandidate{{InstallationID: 1, RepositoryID: 9, OwnerID: 1, FullName: "not a valid repo"}},
	}
	if err := store.CreateSession(ctx, badCandSess); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ChooseRepo(ctx, "fam1", "badcand", "admin1", 9, baseTime); err == nil {
		t.Error("ChooseRepo accepted invalid repo name")
	}
}

func TestDALStoreAndServiceErrorPropagation(t *testing.T) {
	ctx := context.Background()
	errDB := errors.New("db unavailable")
	mem := newFakeMembership()
	mem.setAdmin("fam1", "admin1", true)

	// GetDB errors on every DALStore method.
	badStore, _ := NewDALStore(func(context.Context) (dal.DB, error) { return nil, errDB }, mem)
	if err := badStore.CreateSession(ctx, &Session{ID: "x"}); !errors.Is(err, errDB) {
		t.Errorf("CreateSession getDB = %v", err)
	}
	if _, _, err := badStore.ConsumeSession(ctx, "x", nil, "u", baseTime); !errors.Is(err, errDB) {
		t.Errorf("ConsumeSession getDB = %v", err)
	}
	if err := badStore.CompleteSession(ctx, "x", baseTime, baseTime, 1, nil, nil, false); !errors.Is(err, errDB) {
		t.Errorf("CompleteSession getDB = %v", err)
	}
	if _, err := badStore.GetSession(ctx, "x"); !errors.Is(err, errDB) {
		t.Errorf("GetSession getDB = %v", err)
	}
	if _, err := badStore.ChooseRepo(ctx, "fam1", "x", "u", 1, baseTime); !errors.Is(err, errDB) {
		t.Errorf("ChooseRepo getDB = %v", err)
	}
	if err := badStore.StopSaving(ctx, "fam1", "u", baseTime); !errors.Is(err, errDB) {
		t.Errorf("StopSaving getDB = %v", err)
	}
	if _, _, _, err := badStore.GetStatusData(ctx, "fam1", "u"); !errors.Is(err, errDB) {
		t.Errorf("GetStatusData getDB = %v", err)
	}
	if _, err := badStore.IsSpaceAdmin(ctx, "fam1", "u"); !errors.Is(err, errDB) {
		t.Errorf("IsSpaceAdmin getDB = %v", err)
	}
	if _, err := badStore.HasWaitingRecord(ctx, "fam1"); !errors.Is(err, errDB) {
		t.Errorf("HasWaitingRecord getDB = %v", err)
	}
	if _, err := badStore.DeleteExpiredSession(ctx, "x", baseTime); !errors.Is(err, errDB) {
		t.Errorf("DeleteExpiredSession getDB = %v", err)
	}

	// Membership error propagation.
	db := sneatcoretesting.NewInMemoryTestDB()
	mem.err = errors.New("membership down")
	memStore, _ := NewDALStore(func(context.Context) (dal.DB, error) { return db, nil }, mem)
	svcMemErr, _ := NewService(Config{
		Store: memStore, GitHub: &fakeGitHubClient{}, Saver: &fakeSaver{}, Queue: &fakeQueue{}, OAuthClientID: "cid",
	})
	if _, err := svcMemErr.Start(ctx, "admin1", "fam1"); !errors.Is(err, mem.err) {
		t.Errorf("Start membership err = %v", err)
	}
	if _, err := svcMemErr.Status(ctx, "admin1", "fam1"); !errors.Is(err, mem.err) {
		t.Errorf("Status membership err = %v", err)
	}
	if _, err := svcMemErr.StopSaving(ctx, "admin1", "fam1"); !errors.Is(err, mem.err) {
		t.Errorf("StopSaving membership err = %v", err)
	}
	// Member check error (admin=false, member=err).
	mem.err = nil
	memberErrChecker := &splitMembership{adminVal: false, memberErr: errors.New("member err")}
	splitStore, _ := NewDALStore(func(context.Context) (dal.DB, error) { return db, nil }, memberErrChecker)
	if _, _, _, err := splitStore.GetStatusData(ctx, "fam1", "u1"); !errors.Is(err, memberErrChecker.memberErr) {
		t.Errorf("GetStatusData memberErr = %v", err)
	}
	// ConsumeSession membership error.
	mem.setAdmin("fam1", "admin1", true)
	goodStore, _ := NewDALStore(func(context.Context) (dal.DB, error) { return db, nil }, mem)
	goodSvc, _ := NewService(Config{
		Store: goodStore, GitHub: &fakeGitHubClient{}, Saver: &fakeSaver{}, Queue: &fakeQueue{},
		OAuthClientID: "cid", Clock: func() time.Time { return baseTime },
	})
	st, _ := goodSvc.Start(ctx, "admin1", "fam1")
	mem.err = errors.New("membership down")
	if _, err := goodSvc.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, st.AuthorizeURL), Code: "c"}); !errors.Is(err, mem.err) {
		t.Errorf("Complete membership err = %v", err)
	}
	mem.err = nil

	// Fault-injection sweep across full connect flow (Start -> Complete -> RepoChoices -> ChooseRepo -> Status -> StopSaving).
	for name, op := range map[string]func(dal.DB) error{
		"start": func(fdb dal.DB) error {
			s := mustSvc(t, fdb, mem)
			_, err := s.Start(ctx, "admin1", "fam1")
			return err
		},
		"complete": func(fdb dal.DB) error {
			s := mustSvc(t, fdb, mem)
			return s.store.CreateSession(ctx, &Session{}) // unreachable placeholder replaced below
		},
	} {
		if name == "complete" {
			continue
		}
		if err := faultdb.Sweep(func() (dal.DB, func(dal.DB) error) {
			d := sneatcoretesting.NewInMemoryTestDB()
			seedSpace(t, d, "fam1", coretypes.SpaceTypeFamily)
			return d, op
		}); err != nil {
			t.Errorf("sweep %s: %v", name, err)
		}
	}

	// Sweep Complete, RepoChoices, ChooseRepo, Status, StopSaving with seeded state.
	for _, tc := range []struct {
		name string
		run  func(d dal.DB) (dal.DB, func(dal.DB) error)
	}{
		{
			name: "complete",
			run: func(d dal.DB) (dal.DB, func(dal.DB) error) {
				s := mustSvc(t, d, mem)
				st, err := s.Start(ctx, "admin1", "fam1")
				if err != nil {
					t.Fatal(err)
				}
				state := extractState(t, st.AuthorizeURL)
				return d, func(fdb dal.DB) error {
					_, err := mustSvc(t, fdb, mem).Complete(ctx, "admin1", CompleteRequest{State: state, Code: "c"})
					return err
				}
			},
		},
		{
			name: "repo_choices",
			run: func(d dal.DB) (dal.DB, func(dal.DB) error) {
				s := mustSvc(t, d, mem)
				st, _ := s.Start(ctx, "admin1", "fam1")
				comp, _ := s.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, st.AuthorizeURL), Code: "c"})
				return d, func(fdb dal.DB) error {
					_, err := mustSvc(t, fdb, mem).RepoChoices(ctx, "admin1", "fam1", comp.SessionID)
					return err
				}
			},
		},
		{
			name: "choose_repo",
			run: func(d dal.DB) (dal.DB, func(dal.DB) error) {
				s := mustSvc(t, d, mem)
				st, _ := s.Start(ctx, "admin1", "fam1")
				comp, _ := s.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, st.AuthorizeURL), Code: "c"})
				return d, func(fdb dal.DB) error {
					_, err := mustSvc(t, fdb, mem).ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: comp.SessionID, RepositoryID: "101"})
					return err
				}
			},
		},
		{
			name: "choose_repo_retry",
			run: func(d dal.DB) (dal.DB, func(dal.DB) error) {
				s := mustSvc(t, d, mem)
				st, _ := s.Start(ctx, "admin1", "fam1")
				comp, _ := s.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, st.AuthorizeURL), Code: "c"})
				_, _ = s.ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: comp.SessionID, RepositoryID: "101"})
				return d, func(fdb dal.DB) error {
					_, err := mustSvc(t, fdb, mem).ChooseRepo(ctx, "admin1", ChooseRequest{SpaceID: "fam1", SessionID: comp.SessionID, RepositoryID: "101"})
					return err
				}
			},
		},
		{
			name: "cleanup_session",
			run: func(d dal.DB) (dal.DB, func(dal.DB) error) {
				s := mustSvc(t, d, mem)
				st, _ := s.Start(ctx, "admin1", "fam1")
				sessID, _, _ := strings.Cut(extractState(t, st.AuthorizeURL), ".")
				return d, func(fdb dal.DB) error {
					s2 := mustSvc(t, fdb, mem)
					s2.now = func() time.Time { return baseTime.Add(2 * time.Hour) }
					return s2.CleanupSession(ctx, sessID)
				}
			},
		},
		{
			name: "status",
			run: func(d dal.DB) (dal.DB, func(dal.DB) error) {
				seedGrant(t, d, "fam1", dbo4ovdb.GitHubGrantDbo{
					InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusActive,
					AutoSave: true, RepositoryID: 101, OwnerID: 7001, LastSavedAt: baseTime,
				})
				seedPending(t, d, "fam1", "listus/lists/l1")
				return d, func(fdb dal.DB) error {
					_, err := mustSvc(t, fdb, mem).Status(ctx, "admin1", "fam1")
					return err
				}
			},
		},
		{
			name: "stop_saving",
			run: func(d dal.DB) (dal.DB, func(dal.DB) error) {
				seedGrant(t, d, "fam1", dbo4ovdb.GitHubGrantDbo{
					InstallationID: 1, Repo: "alice/v", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusActive,
					AutoSave: true, RepositoryID: 101, OwnerID: 7001,
				})
				return d, func(fdb dal.DB) error {
					_, err := mustSvc(t, fdb, mem).StopSaving(ctx, "admin1", "fam1")
					return err
				}
			},
		},
	} {
		t.Run("sweep_"+tc.name, func(t *testing.T) {
			if err := faultdb.Sweep(func() (dal.DB, func(dal.DB) error) {
				d := sneatcoretesting.NewInMemoryTestDB()
				seedSpace(t, d, "fam1", coretypes.SpaceTypeFamily)
				return tc.run(d)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type splitMembership struct {
	adminVal  bool
	memberErr error
}

func (s *splitMembership) IsSpaceAdmin(context.Context, dal.ReadSession, coretypes.SpaceID, string) (bool, error) {
	return s.adminVal, nil
}

func (s *splitMembership) IsSpaceMember(context.Context, dal.ReadSession, coretypes.SpaceID, string) (bool, error) {
	return false, s.memberErr
}

func mustSvc(t *testing.T, db dal.DB, mem *fakeMembership) *Service {
	t.Helper()
	store, err := NewDALStore(func(context.Context) (dal.DB, error) { return db, nil }, mem)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(Config{
		Store: store,
		GitHub: &fakeGitHubClient{
			authz: token4ovdb.UserAuthorization{
				GitHubUserID:  7001,
				Installations: []token4ovdb.UserInstallation{{ID: 1, AccountLogin: "alice", AccountType: "User"}},
				Repositories: []token4ovdb.UserRepository{
					{InstallationID: 1, ID: 101, FullName: "alice/v", DefaultBranch: "main", OwnerID: 7001, Private: true, Admin: true},
				},
			},
		},
		Saver:         &fakeSaver{},
		Queue:         &fakeQueue{},
		OAuthClientID: "cid",
		InstallURL:    "https://github.com/apps/sneat-app/installations/new",
		Clock:         func() time.Time { return baseTime },
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestSessionCleanupAndQueueFailures(t *testing.T) {
	db, _, gh, _, q, svc, now := newTestEnv(t)
	ctx := context.Background()

	// 1. Queue failure in Start: must return error and create NO session.
	q.err = errors.New("cloud tasks down")
	if _, err := svc.Start(ctx, "admin1", "fam1"); err == nil {
		t.Fatal("Start succeeded when queue failed")
	}
	q.err = nil
	// Verify no session exists in the collection.
	collRef := dal.NewCollectionRef(sessionsCollection, "", sessionKey("x").Parent())
	recs, err := dal.ExecuteQueryAndReadAllToRecords(ctx, dal.From(collRef).NewQuery().SelectKeysOnly(0), db)
	if err == nil && len(recs) != 0 {
		t.Fatalf("expected 0 sessions after failed Start enqueue, got %d", len(recs))
	}

	// 2. Queue failure in Complete: must return error and NOT store lists on the session.
	st1, err := svc.Start(ctx, "admin1", "fam1")
	if err != nil {
		t.Fatal(err)
	}
	state1 := extractState(t, st1.AuthorizeURL)
	sess1ID, _, _ := strings.Cut(state1, ".")
	gh.authz = token4ovdb.UserAuthorization{
		GitHubUserID:  7001,
		Installations: []token4ovdb.UserInstallation{{ID: 1, AccountLogin: "alice", AccountType: "User"}},
		Repositories: []token4ovdb.UserRepository{
			{InstallationID: 1, ID: 101, FullName: "alice/priv", Private: true, Admin: true, OwnerID: 7001},
		},
	}
	q.err = errors.New("cloud tasks down")
	if _, err := svc.Complete(ctx, "admin1", CompleteRequest{State: state1, Code: "c"}); err == nil {
		t.Fatal("Complete succeeded when queue failed")
	}
	q.err = nil
	sess1 := new(Session)
	if err := db.Get(ctx, record.NewRecordWithData(sessionKey(sess1ID), sess1)); err != nil {
		t.Fatal(err)
	}
	if sess1.CompletedAt != nil || len(sess1.Candidates) != 0 || len(sess1.Installations) != 0 || sess1.GitHubUserID != 0 {
		t.Fatalf("failed Complete wrote lists onto session: %+v", sess1)
	}

	// 3. Queue failure in RepoChoices (when creating installURL state): must return error.
	stNoInst, err := svc.Start(ctx, "admin1", "fam1")
	if err != nil {
		t.Fatal(err)
	}
	gh.authz = token4ovdb.UserAuthorization{GitHubUserID: 7001}
	compNoInst, err := svc.Complete(ctx, "admin1", CompleteRequest{State: extractState(t, stNoInst.AuthorizeURL), Code: "c"})
	if err != nil {
		t.Fatal(err)
	}
	q.err = errors.New("cloud tasks down")
	if _, err := svc.RepoChoices(ctx, "admin1", "fam1", compNoInst.SessionID); err == nil {
		t.Fatal("RepoChoices succeeded when queue failed")
	}
	q.err = nil

	// 4. CleanupSession with blank ID or missing ID -> ends cleanly with no requeue.
	q.reset()
	if err := svc.CleanupSession(ctx, "  "); err != nil {
		t.Fatalf("CleanupSession(blank) = %v", err)
	}
	if err := svc.CleanupSession(ctx, "does-not-exist"); err != nil {
		t.Fatalf("CleanupSession(missing) = %v", err)
	}
	if len(q.tasks) != 0 {
		t.Fatalf("unexpected requeue for blank/missing session: %+v", q.tasks)
	}

	// 5. CleanupSession ignores non-repo_saving sessions even when expired.
	legacySess := &Session{
		ID:        "legacy-1",
		Operation: "legacy_onboarding",
		CreatedAt: now.Add(-4 * time.Hour),
		ExpiresAt: now.Add(-3 * time.Hour),
	}
	if err := db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, record.NewRecordWithData(sessionKey(legacySess.ID), legacySess))
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.CleanupSession(ctx, legacySess.ID); err != nil {
		t.Fatalf("CleanupSession(legacy) = %v", err)
	}
	if err := db.Get(ctx, record.NewRecordWithData(sessionKey(legacySess.ID), new(Session))); err != nil {
		t.Fatalf("legacy session must not be deleted: %v", err)
	}
	if len(q.tasks) != 0 {
		t.Fatalf("unexpected requeue for legacy session: %+v", q.tasks)
	}

	// 6. CleanupSession on a live repo_saving session requeues for remaining + 1m and keeps it.
	*now = now.Add(20 * time.Minute) // 40m left on sess1 (which expires at baseTime+1h)
	q.reset()
	if err := svc.CleanupSession(ctx, sess1ID); err != nil {
		t.Fatalf("CleanupSession(live) = %v", err)
	}
	if err := db.Get(ctx, record.NewRecordWithData(sessionKey(sess1ID), new(Session))); err != nil {
		t.Fatalf("live session was deleted prematurely: %v", err)
	}
	if len(q.tasks) != 1 || q.tasks[0].Session != sess1ID || q.delays[0] != 40*time.Minute+time.Minute {
		t.Fatalf("live requeue = (%+v, %+v), want delay=41m", q.tasks, q.delays)
	}

	// Queue error during requeue propagates.
	q.err = errors.New("requeue failed")
	if err := svc.CleanupSession(ctx, sess1ID); err == nil {
		t.Fatal("CleanupSession succeeded when requeue failed")
	}
	q.err = nil

	// 7. Once expired, CleanupSession deletes the session (including consumed/failed-sign-in and completed sessions).
	*now = now.Add(41 * time.Minute) // now > baseTime+1h
	q.reset()
	if err := svc.CleanupSession(ctx, sess1ID); err != nil {
		t.Fatalf("CleanupSession(expired failed-sign-in) = %v", err)
	}
	if err := db.Get(ctx, record.NewRecordWithData(sessionKey(sess1ID), new(Session))); !record.IsNotFound(err) {
		t.Fatalf("expired failed-sign-in session still exists: %v", err)
	}
	if err := svc.CleanupSession(ctx, compNoInst.SessionID); err != nil {
		t.Fatalf("CleanupSession(expired completed) = %v", err)
	}
	if err := db.Get(ctx, record.NewRecordWithData(sessionKey(compNoInst.SessionID), new(Session))); !record.IsNotFound(err) {
		t.Fatalf("expired completed session still exists: %v", err)
	}
	if len(q.tasks) != 0 {
		t.Fatalf("unexpected requeue after deletion: %+v", q.tasks)
	}
}
