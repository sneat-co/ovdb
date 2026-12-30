package api4ovdb

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/autosave4ovdb"
	"github.com/sneat-co/ovdb/backend/connect4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
	"github.com/strongo/logus"
)

const (
	testSecretUserToken = "ghu_SECRET_USER_TOKEN_NEVER_LEAK_98765"
	testSecretInstToken = "ghs_SECRET_INSTALL_TOKEN_NEVER_LEAK_54321"
)

type fakeRepoSavingGitHub struct {
	mu            sync.Mutex
	validCodes    map[string]bool
	userID        int64
	installations []fakeGHInstallation
	reposByInst   map[int64][]fakeGHRepo
	failRepos     bool
	rateLimitUser bool
}

type fakeGHInstallation struct {
	ID      int64
	Account string
	Type    string
}

type fakeGHRepo struct {
	ID            int64
	FullName      string
	Private       bool
	Archived      bool
	DefaultBranch string
	OwnerID       int64
	Admin         bool
}

func (f *fakeRepoSavingGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/login/oauth/access_token":
		_ = r.ParseForm()
		code := r.FormValue("code")
		if !f.validCodes[code] {
			_, _ = w.Write([]byte(`{"error":"bad_verification_code"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"bearer"}`, testSecretUserToken)

	case r.Method == http.MethodGet && r.URL.Path == "/user":
		if r.Header.Get("Authorization") != "Bearer "+testSecretUserToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.rateLimitUser {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limit exceeded"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":%d,"login":"alice"}`, f.userID)

	case r.Method == http.MethodGet && r.URL.Path == "/user/installations":
		if r.Header.Get("Authorization") != "Bearer "+testSecretUserToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		page, perPage := parsePagination(r)
		slice := paginate(f.installations, page, perPage)
		type outAccount struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}
		type outInst struct {
			ID      int64      `json:"id"`
			Account outAccount `json:"account"`
		}
		items := make([]outInst, len(slice))
		for i, inst := range slice {
			items[i] = outInst{ID: inst.ID, Account: outAccount{Login: inst.Account, Type: inst.Type}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(f.installations), "installations": items})

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/user/installations/") && strings.HasSuffix(r.URL.Path, "/repositories"):
		if r.Header.Get("Authorization") != "Bearer "+testSecretUserToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.failRepos {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"message":"upstream failure"}`))
			return
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/user/installations/"), "/repositories")
		instID, _ := strconv.ParseInt(mid, 10, 64)
		all := f.reposByInst[instID]
		page, perPage := parsePagination(r)
		slice := paginate(all, page, perPage)
		type outOwner struct {
			ID int64 `json:"id"`
		}
		type outPerm struct {
			Admin bool `json:"admin"`
		}
		type outRepo struct {
			ID            int64    `json:"id"`
			FullName      string   `json:"full_name"`
			Private       bool     `json:"private"`
			Archived      bool     `json:"archived"`
			DefaultBranch string   `json:"default_branch"`
			Owner         outOwner `json:"owner"`
			Permissions   outPerm  `json:"permissions"`
		}
		items := make([]outRepo, len(slice))
		for i, rp := range slice {
			items[i] = outRepo{
				ID: rp.ID, FullName: rp.FullName, Private: rp.Private,
				Archived: rp.Archived, DefaultBranch: rp.DefaultBranch,
				Owner: outOwner{ID: rp.OwnerID}, Permissions: outPerm{Admin: rp.Admin},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(all), "repositories": items})

	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/app/installations/") && strings.HasSuffix(r.URL.Path, "/access_tokens"):
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      testSecretInstToken,
			"expires_at": time.Now().Add(time.Hour),
		})

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func parsePagination(r *http.Request) (page, perPage int) {
	page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	if page <= 0 {
		page = 1
	}
	perPage, _ = strconv.Atoi(r.URL.Query().Get("per_page"))
	if perPage <= 0 {
		perPage = 100
	}
	return page, perPage
}

func paginate[T any](items []T, page, perPage int) []T {
	start := (page - 1) * perPage
	if start >= len(items) {
		return nil
	}
	end := min(start+perPage, len(items))
	return items[start:end]
}

type apiRoundTripFunc func(*http.Request) (*http.Response, error)

func (f apiRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type repoSavingMembership struct {
	mu      sync.Mutex
	admins  map[string]map[string]bool
	members map[string]map[string]bool
}

func newRepoSavingMembership() *repoSavingMembership {
	return &repoSavingMembership{
		admins:  make(map[string]map[string]bool),
		members: make(map[string]map[string]bool),
	}
}

func (m *repoSavingMembership) setAdmin(spaceID, userID string, v bool) {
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

func (m *repoSavingMembership) setMember(spaceID, userID string, v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.members[spaceID] == nil {
		m.members[spaceID] = make(map[string]bool)
	}
	m.members[spaceID][userID] = v
}

func (m *repoSavingMembership) IsSpaceAdmin(_ context.Context, _ dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.admins[string(spaceID)][userID], nil
}

func (m *repoSavingMembership) IsSpaceMember(_ context.Context, _ dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.members[string(spaceID)][userID], nil
}

type repoSavingQueue struct {
	mu      sync.Mutex
	tasks   []autosave4ovdb.Task
	failErr error
}

func (q *repoSavingQueue) Enqueue(_ context.Context, task autosave4ovdb.Task, _ time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failErr != nil {
		return q.failErr
	}
	q.tasks = append(q.tasks, task)
	return nil
}

type repoSavingHarness struct {
	t          *testing.T
	db         dal.DB
	gh         *fakeRepoSavingGitHub
	mem        *repoSavingMembership
	queue      *repoSavingQueue
	now        time.Time
	logBuf     bytes.Buffer
	logMu      sync.Mutex
	answers    []string
	sessionIDs []string
}

func (h *repoSavingHarness) logf(format string, args ...any) {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	_, _ = fmt.Fprintf(&h.logBuf, format+"\n", args...)
}

func newRepoSavingHarness(t *testing.T) *repoSavingHarness {
	t.Helper()
	h := &repoSavingHarness{
		t:   t,
		db:  sneatcoretesting.NewInMemoryTestDB(),
		mem: newRepoSavingMembership(),
		gh: &fakeRepoSavingGitHub{
			validCodes:  map[string]bool{"code-1": true, "code-2": true, "code-3": true},
			userID:      7001,
			reposByInst: make(map[int64][]fakeGHRepo),
		},
		queue: &repoSavingQueue{},
		now:   time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC),
	}

	// Capture standard log and logus output to verify GitHub tokens are never logged.
	origLogOut := log.Writer()
	log.SetOutput(&syncWriter{mu: &h.logMu, buf: &h.logBuf})
	t.Cleanup(func() { log.SetOutput(origLogOut) })
	logus.AddLogEntryHandler(&capturingLogHandler{h: h})

	// Configure auth seam so each request passes its caller in X-Test-User.
	origBody := verifyAuthenticatedRequestAndDecodeBody
	origCtx := verifyRequestAndCreateUserContext
	t.Cleanup(func() {
		verifyAuthenticatedRequestAndDecodeBody = origBody
		verifyRequestAndCreateUserContext = origCtx
	})
	verifyAuthenticatedRequestAndDecodeBody = func(w http.ResponseWriter, r *http.Request, _ verify.RequestOptions, req facade.Request) (facade.ContextWithUser, error) {
		if err := json.NewDecoder(r.Body).Decode(req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return nil, err
		}
		return facade.NewContextWithUserID(r.Context(), r.Header.Get("X-Test-User")), nil
	}
	verifyRequestAndCreateUserContext = func(w http.ResponseWriter, r *http.Request, _ verify.RequestOptions) (facade.ContextWithUser, error) {
		return facade.NewContextWithUserID(r.Context(), r.Header.Get("X-Test-User")), nil
	}

	// Build real Minter, real InstallationVerifier, real NewRepoSaving, and connect4ovdb.Service
	// wired to our fake GitHub HTTP transport (no real network, no TCP ports).
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	httpClient := &http.Client{
		Transport: apiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			h.gh.ServeHTTP(rec, r)
			resp := rec.Result()
			resp.Request = r
			return resp, nil
		}),
	}
	minter, err := token4ovdb.NewMinter("4209800", pemBytes,
		token4ovdb.WithAPIBaseURL("https://api.github.test"),
		token4ovdb.WithHTTPClient(httpClient),
		token4ovdb.WithNow(func() time.Time { return h.now }),
	)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := token4ovdb.NewInstallationVerifier("Iv1.sneatapp", "secret-should-not-leak",
		token4ovdb.WithVerifierOAuthBaseURL("https://github.test"),
		token4ovdb.WithVerifierAPIBaseURL("https://api.github.test"),
		token4ovdb.WithVerifierHTTPClient(httpClient),
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv(const4ovdb.EnvGitHubAppInstallURL, "https://github.com/apps/sneat-app/installations/new")
	facade4ovdb.ConfigureSpaceMembershipResolver(h.mem)
	t.Cleanup(func() {
		facade4ovdb.ConfigureSpaceMembershipResolver(nil)
		facade4ovdb.ConfigureRepoSaving(nil)
	})

	getDB := func(context.Context) (dal.DB, error) { return h.db, nil }
	rs, err := facade4ovdb.NewRepoSaving(getDB, minter, verifier, httpClient, h.queue)
	if err != nil {
		t.Fatal(err)
	}
	// Replace rs.Service with one sharing the injectable clock so expiry tests have zero sleeps.
	store, err := connect4ovdb.NewDALStore(getDB, h.mem)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := connect4ovdb.NewService(connect4ovdb.Config{
		Store:         store,
		GitHub:        verifier,
		Saver:         rs.Saver,
		Queue:         h.queue,
		OAuthClientID: verifier.ClientID(),
		InstallURL:    "https://github.com/apps/sneat-app/installations/new",
		Clock:         func() time.Time { return h.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	rs.Service = svc
	facade4ovdb.ConfigureRepoSaving(rs)

	h.seedSpace("fam1", coretypes.SpaceTypeFamily, "admin1")
	h.seedSpace("pers1", coretypes.SpaceTypePersonal, "admin1")
	h.mem.setAdmin("fam1", "admin1", true)
	h.mem.setMember("fam1", "member1", true)
	h.mem.setAdmin("pers1", "admin1", true)
	return h
}

func (h *repoSavingHarness) seedSpace(spaceID string, typ coretypes.SpaceType, userID string) {
	h.t.Helper()
	entry := dbo4spaceus.NewSpaceEntry(coretypes.SpaceID(spaceID))
	entry.Data.Type = typ
	entry.Data.Status = dbmodels.StatusActive
	entry.Data.Title = spaceID
	entry.Data.UserIDs = []string{userID}
	entry.Data.CreatedAt = h.now
	entry.Data.CreatedBy = userID
	entry.Data.UpdatedAt = h.now
	entry.Data.UpdatedBy = userID
	entry.Data.Version = 1
	if err := h.db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, entry.Record)
	}); err != nil {
		h.t.Fatalf("seedSpace: %v", err)
	}
}

func (h *repoSavingHarness) call(handler http.HandlerFunc, method, target, userID string, body any) *httptest.ResponseRecorder {
	h.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", userID)
	w := httptest.NewRecorder()
	handler(w, req)
	h.answers = append(h.answers, w.Body.String())
	return w
}

func (h *repoSavingHarness) assertNoSecretTokensLeaked() {
	h.t.Helper()
	for _, secret := range []string{testSecretUserToken, testSecretInstToken, "secret-should-not-leak"} {
		for i, ans := range h.answers {
			if strings.Contains(ans, secret) {
				h.t.Fatalf("secret %q leaked in HTTP answer #%d: %s", secret, i, ans)
			}
		}
		h.logMu.Lock()
		logs := h.logBuf.String()
		h.logMu.Unlock()
		if strings.Contains(logs, secret) {
			h.t.Fatalf("secret %q leaked in logs: %s", secret, logs)
		}
		// Inspect every stored session and grant record.
		for _, sid := range h.sessionIDs {
			sess := new(connect4ovdb.Session)
			key := record.NewKeyWithParentAndID(record.NewKeyWithID("ext", string(const4ovdb.ExtensionID)), "connectionSessions", sid)
			if err := h.db.Get(context.Background(), record.NewRecordWithData(key, sess)); err == nil {
				raw, _ := json.Marshal(sess)
				if strings.Contains(string(raw), secret) {
					h.t.Fatalf("secret %q stored in session %s: %s", secret, sid, raw)
				}
			}
		}
		for _, sp := range []coretypes.SpaceID{"fam1", "pers1"} {
			grant := dal4ovdb.NewGitHubGrantEntry(sp)
			if err := h.db.Get(context.Background(), grant.Record); err == nil {
				raw, _ := json.Marshal(grant.Data)
				if strings.Contains(string(raw), secret) {
					h.t.Fatalf("secret %q stored in grant %s: %s", secret, sp, raw)
				}
			}
		}
	}
}

func decodeCodedError(t *testing.T, w *httptest.ResponseRecorder) (code, msg string) {
	t.Helper()
	var body codedErrorResponse
	if err := json.NewDecoder(bytes.NewReader(w.Body.Bytes())).Decode(&body); err != nil {
		t.Fatalf("decode error body %q: %v", w.Body.String(), err)
	}
	return body.Error.Code, body.Error.Message
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

type capturingLogHandler struct {
	h *repoSavingHarness
}

func (l *capturingLogHandler) Log(_ context.Context, entry logus.LogEntry) error {
	l.h.logf("%v", entry)
	return nil
}

func TestRepoSavingEndpoints_FirstInstallAndAlreadyInstalledMultiPage(t *testing.T) {
	h := newRepoSavingHarness(t)
	defer h.assertNoSecretTokensLeaked()

	// 1. Happy path for a FIRST INSTALL (no installations yet).
	wStart := h.call(httpPostStartRepoSaving, http.MethodPost, "/v0/ovdb/start_repo_saving", "admin1", map[string]any{"spaceID": "fam1"})
	if wStart.Code != http.StatusOK {
		t.Fatalf("start: %d %s", wStart.Code, wStart.Body.String())
	}
	var startRes connect4ovdb.StartResult
	_ = json.Unmarshal(wStart.Body.Bytes(), &startRes)
	u, err := url.Parse(startRes.AuthorizeURL)
	if err != nil || u.Query().Get("client_id") != "Iv1.sneatapp" || u.Query().Has("redirect_uri") {
		t.Fatalf("authorizeURL = %q", startRes.AuthorizeURL)
	}
	state1 := u.Query().Get("state")

	wComp1 := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{
		"state": state1, "code": "code-1", "installationID": 99999, // browser installationID must be ignored
	})
	if wComp1.Code != http.StatusOK {
		t.Fatalf("complete1: %d %s", wComp1.Code, wComp1.Body.String())
	}
	var comp1 connect4ovdb.CompleteResult
	_ = json.Unmarshal(wComp1.Body.Bytes(), &comp1)
	h.sessionIDs = append(h.sessionIDs, comp1.SessionID)
	if comp1.SpaceID != "fam1" || comp1.SpaceType != "family" || comp1.SessionID == "" {
		t.Fatalf("comp1 = %+v", comp1)
	}

	wCh1 := h.call(httpGetRepoChoices, http.MethodGet, "/v0/ovdb/repo_choices?spaceID=fam1&sessionID="+comp1.SessionID, "admin1", nil)
	if wCh1.Code != http.StatusOK {
		t.Fatalf("choices1: %d %s", wCh1.Code, wCh1.Body.String())
	}
	var ch1 connect4ovdb.ChoicesResult
	_ = json.Unmarshal(wCh1.Body.Bytes(), &ch1)
	if ch1.Reason != connect4ovdb.ReasonNoRepository || ch1.InstallURL == "" || len(ch1.ManageLinks) != 0 || len(ch1.Choices) != 0 {
		t.Fatalf("first install choices = %+v", ch1)
	}
	iu, _ := url.Parse(ch1.InstallURL)
	if iu.Path != "/apps/sneat-app/installations/new/permissions" || iu.Query().Get("target_id") != "7001" || iu.Query().Has("suggested_target_id") {
		t.Fatalf("installURL = %q", ch1.InstallURL)
	}
	state2 := iu.Query().Get("state")

	// 2. User installs App across 2 installations (person + org), with >100 repos (2 pages),
	// plus public, archived, and read-only repos that must NOT be offered.
	h.gh.installations = []fakeGHInstallation{
		{ID: 10, Account: "alice", Type: "User"},
		{ID: 20, Account: "acme", Type: "Organization"},
	}
	inst10Repos := make([]fakeGHRepo, 0, 105)
	for i := range 102 {
		inst10Repos = append(inst10Repos, fakeGHRepo{
			ID: int64(1000 + i), FullName: fmt.Sprintf("alice/priv-%03d", i),
			Private: true, Archived: false, DefaultBranch: "main", OwnerID: 7001, Admin: true,
		})
	}
	inst10Repos = append(inst10Repos,
		fakeGHRepo{ID: 2001, FullName: "alice/public-one", Private: false, Archived: false, DefaultBranch: "main", OwnerID: 7001, Admin: true},
		fakeGHRepo{ID: 2002, FullName: "alice/archived-one", Private: true, Archived: true, DefaultBranch: "main", OwnerID: 7001, Admin: true},
	)
	h.gh.reposByInst[10] = inst10Repos
	h.gh.reposByInst[20] = []fakeGHRepo{
		{ID: 3001, FullName: "acme/readonly", Private: true, Archived: false, DefaultBranch: "main", OwnerID: 8001, Admin: false},
		{ID: 3002, FullName: "acme/empty-org-vault", Private: true, Archived: false, DefaultBranch: "", OwnerID: 8001, Admin: true},
	}

	wComp2 := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{
		"state": state2, "code": "code-2", "installationID": "10", "setupAction": "install",
	})
	if wComp2.Code != http.StatusOK {
		t.Fatalf("complete2: %d %s", wComp2.Code, wComp2.Body.String())
	}
	var comp2 connect4ovdb.CompleteResult
	_ = json.Unmarshal(wComp2.Body.Bytes(), &comp2)
	h.sessionIDs = append(h.sessionIDs, comp2.SessionID)

	wCh2 := h.call(httpGetRepoChoices, http.MethodGet, "/v0/ovdb/repo_choices?spaceID=fam1&sessionID="+comp2.SessionID, "admin1", nil)
	if wCh2.Code != http.StatusOK {
		t.Fatalf("choices2: %d %s", wCh2.Code, wCh2.Body.String())
	}
	var ch2 connect4ovdb.ChoicesResult
	_ = json.Unmarshal(wCh2.Body.Bytes(), &ch2)
	if ch2.InstallURL != "" {
		t.Fatalf("installURL must be omitted when installations exist: %q", ch2.InstallURL)
	}
	if len(ch2.Choices) != 103 { // 102 private admin from inst 10 + 1 private admin from inst 20
		t.Fatalf("choices len = %d, want 103", len(ch2.Choices))
	}
	for _, c := range ch2.Choices {
		if c.RepositoryID == "2001" || c.RepositoryID == "2002" || c.RepositoryID == "3001" {
			t.Fatalf("forbidden repo offered: %+v", c)
		}
	}
	if len(ch2.ManageLinks) != 2 ||
		ch2.ManageLinks[0].URL != "https://github.com/settings/installations/10" ||
		ch2.ManageLinks[1].URL != "https://github.com/organizations/acme/settings/installations/20" {
		t.Fatalf("manageLinks = %+v", ch2.ManageLinks)
	}

	// Candidate NOT in list (e.g. read-only repo 3001 or unknown 9999) -> 403 coded no_access.
	for _, badID := range []string{"2001", "2002", "3001", "9999"} {
		wBad := h.call(httpPostChooseRepo, http.MethodPost, "/v0/ovdb/choose_repo", "admin1", map[string]any{
			"spaceID": "fam1", "sessionID": comp2.SessionID, "repositoryID": badID,
		})
		if wBad.Code != http.StatusForbidden {
			t.Fatalf("choose %s status = %d %s", badID, wBad.Code, wBad.Body.String())
		}
		if code, _ := decodeCodedError(t, wBad); code != string(connect4ovdb.ReasonNoAccess) {
			t.Fatalf("choose %s code = %q, want no_access", badID, code)
		}
	}

	// Repeated choose_repo after StartSaving fails -> succeeds on retry for the same repo.
	h.queue.failErr = errors.New("cloud tasks busy")
	wFail := h.call(httpPostChooseRepo, http.MethodPost, "/v0/ovdb/choose_repo", "admin1", map[string]any{
		"spaceID": "fam1", "sessionID": comp2.SessionID, "repositoryID": "3002",
	})
	if wFail.Code != http.StatusServiceUnavailable {
		t.Fatalf("choose on StartSaving failure: %d %s", wFail.Code, wFail.Body.String())
	}
	h.queue.failErr = nil

	wChoose := h.call(httpPostChooseRepo, http.MethodPost, "/v0/ovdb/choose_repo", "admin1", map[string]any{
		"spaceID": "fam1", "sessionID": comp2.SessionID, "repositoryID": "3002",
	})
	if wChoose.Code != http.StatusOK {
		t.Fatalf("repeated choose: %d %s", wChoose.Code, wChoose.Body.String())
	}
	var st connect4ovdb.Status
	_ = json.Unmarshal(wChoose.Body.Bytes(), &st)
	if st.State != connect4ovdb.StateFirstSave || !st.CanManage || st.Repository == nil || st.Repository.FullName != "acme/empty-org-vault" {
		t.Fatalf("choose status = %+v", st)
	}

	// 3. Second Space ("pers1") connected to the SAME repository (3002), then to ANOTHER repository (1000).
	for _, repoID := range []string{"3002", "1000"} {
		wS := h.call(httpPostStartRepoSaving, http.MethodPost, "/v0/ovdb/start_repo_saving", "admin1", map[string]any{"spaceID": "pers1"})
		var sr connect4ovdb.StartResult
		_ = json.Unmarshal(wS.Body.Bytes(), &sr)
		pu, _ := url.Parse(sr.AuthorizeURL)
		wC := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{
			"state": pu.Query().Get("state"), "code": "code-3",
		})
		var cr connect4ovdb.CompleteResult
		_ = json.Unmarshal(wC.Body.Bytes(), &cr)
		h.sessionIDs = append(h.sessionIDs, cr.SessionID)
		if cr.SpaceID != "pers1" || cr.SpaceType != "personal" {
			t.Fatalf("pers1 complete = %+v", cr)
		}
		wCh := h.call(httpPostChooseRepo, http.MethodPost, "/v0/ovdb/choose_repo", "admin1", map[string]any{
			"spaceID": "pers1", "sessionID": cr.SessionID, "repositoryID": repoID,
		})
		if wCh.Code != http.StatusOK {
			t.Fatalf("pers1 choose %s: %d %s", repoID, wCh.Code, wCh.Body.String())
		}
	}
	// Verify fam1 still points to 3002 while pers1 points to 1000.
	gFam := dal4ovdb.NewGitHubGrantEntry("fam1")
	_ = h.db.Get(context.Background(), gFam.Record)
	gPers := dal4ovdb.NewGitHubGrantEntry("pers1")
	_ = h.db.Get(context.Background(), gPers.Record)
	if gFam.Data.RepositoryID != 3002 || gPers.Data.RepositoryID != 1000 {
		t.Fatalf("grants fam=%d pers=%d", gFam.Data.RepositoryID, gPers.Data.RepositoryID)
	}
}

func TestRepoSavingEndpoints_SecurityStatesAndErrors(t *testing.T) {
	h := newRepoSavingHarness(t)
	defer h.assertNoSecretTokensLeaked()

	h.gh.installations = []fakeGHInstallation{{ID: 10, Account: "alice", Type: "User"}}
	h.gh.reposByInst[10] = []fakeGHRepo{
		{ID: 101, FullName: "alice/vault", Private: true, DefaultBranch: "main", OwnerID: 7001, Admin: true},
	}

	startState := func(spaceID, userID string) string {
		t.Helper()
		w := h.call(httpPostStartRepoSaving, http.MethodPost, "/v0/ovdb/start_repo_saving", userID, map[string]any{"spaceID": spaceID})
		if w.Code != http.StatusOK {
			t.Fatalf("start: %d %s", w.Code, w.Body.String())
		}
		var res connect4ovdb.StartResult
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		u, _ := url.Parse(res.AuthorizeURL)
		return u.Query().Get("state")
	}

	// State used twice -> session_expired.
	st1 := startState("fam1", "admin1")
	w1 := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{"state": st1, "code": "code-1"})
	if w1.Code != http.StatusOK {
		t.Fatalf("first complete: %d %s", w1.Code, w1.Body.String())
	}
	w2 := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{"state": st1, "code": "code-1"})
	if code, _ := decodeCodedError(t, w2); w2.Code != http.StatusGone || code != string(connect4ovdb.ReasonSessionExpired) {
		t.Fatalf("reuse state: %d %s", w2.Code, w2.Body.String())
	}

	// Other user -> different_account.
	stOther := startState("fam1", "admin1")
	wOther := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "other-user", map[string]any{"state": stOther, "code": "code-1"})
	if code, _ := decodeCodedError(t, wOther); wOther.Code != http.StatusForbidden || code != string(connect4ovdb.ReasonDifferentAccount) {
		t.Fatalf("other user: %d %s", wOther.Code, wOther.Body.String())
	}

	// Expired state -> session_expired.
	h.now = h.now.Add(61 * time.Minute)
	wExp := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{"state": stOther, "code": "code-1"})
	if code, _ := decodeCodedError(t, wExp); wExp.Code != http.StatusGone || code != string(connect4ovdb.ReasonSessionExpired) {
		t.Fatalf("expired state: %d %s", wExp.Code, wExp.Body.String())
	}

	// setupAction=request -> approval_pending.
	stApp := startState("fam1", "admin1")
	wApp := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{"state": stApp, "setupAction": "request"})
	if code, _ := decodeCodedError(t, wApp); wApp.Code != http.StatusConflict || code != string(connect4ovdb.ReasonApprovalPending) {
		t.Fatalf("approval_pending: %d %s", wApp.Code, wApp.Body.String())
	}

	// GitHub rate limit & upstream error -> github_busy / unknown, never leaking token.
	stRL := startState("fam1", "admin1")
	h.gh.rateLimitUser = true
	wRL := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{"state": stRL, "code": "code-1"})
	h.gh.rateLimitUser = false
	if code, _ := decodeCodedError(t, wRL); code != string(connect4ovdb.ReasonGitHubBusy) {
		t.Fatalf("rate limit: %d %s", wRL.Code, wRL.Body.String())
	}

	stErr := startState("fam1", "admin1")
	h.gh.failRepos = true
	wErr := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{"state": stErr, "code": "code-1"})
	h.gh.failRepos = false
	if code, _ := decodeCodedError(t, wErr); code != string(connect4ovdb.ReasonUnknown) {
		t.Fatalf("upstream err: %d %s", wErr.Code, wErr.Body.String())
	}

	// No longer admin at complete -> 403 Forbidden.
	stDemoteComp := startState("fam1", "admin1")
	h.mem.setAdmin("fam1", "admin1", false)
	wDC := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{"state": stDemoteComp, "code": "code-1"})
	if wDC.Code != http.StatusForbidden {
		t.Fatalf("demoted at complete: %d %s", wDC.Code, wDC.Body.String())
	}
	h.mem.setAdmin("fam1", "admin1", true)

	// No longer admin at choose -> 403 Forbidden.
	stDemoteChoose := startState("fam1", "admin1")
	wCompOK := h.call(httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", "admin1", map[string]any{"state": stDemoteChoose, "code": "code-1"})
	var compOK connect4ovdb.CompleteResult
	_ = json.Unmarshal(wCompOK.Body.Bytes(), &compOK)
	h.sessionIDs = append(h.sessionIDs, compOK.SessionID)
	h.mem.setAdmin("fam1", "admin1", false)
	wDCh := h.call(httpPostChooseRepo, http.MethodPost, "/v0/ovdb/choose_repo", "admin1", map[string]any{
		"spaceID": "fam1", "sessionID": compOK.SessionID, "repositoryID": "101",
	})
	if wDCh.Code != http.StatusForbidden {
		t.Fatalf("demoted at choose: %d %s", wDCh.Code, wDCh.Body.String())
	}
	h.mem.setAdmin("fam1", "admin1", true)

	// Status for EVERY state (off, first_save, on, problem, stopped), for member & stranger (forbidden).
	wStranger := h.call(httpGetRepoSaving, http.MethodGet, "/v0/ovdb/repo_saving?spaceID=fam1", "stranger", nil)
	if wStranger.Code != http.StatusForbidden {
		t.Fatalf("stranger status = %d %s", wStranger.Code, wStranger.Body.String())
	}

	writeGrant := func(g *dbo4ovdb.GitHubGrantDbo) {
		if g == nil {
			_ = h.db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
				return tx.Delete(ctx, dal4ovdb.NewGitHubGrantKey("fam1"))
			})
			return
		}
		g.CreatedAt = h.now
		g.CreatedBy = "admin1"
		entry := dal4ovdb.NewGitHubGrantEntryWithData("fam1", g)
		if err := h.db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return tx.Set(ctx, entry.Record)
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name       string
		grant      *dbo4ovdb.GitHubGrantDbo
		wantState  string
		wantReason connect4ovdb.Reason
	}{
		{"off", nil, connect4ovdb.StateOff, ""},
		{"first_save", &dbo4ovdb.GitHubGrantDbo{
			InstallationID: 10, Repo: "alice/vault", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusActive,
			AutoSave: true, RepositoryID: 101, OwnerID: 7001,
		}, connect4ovdb.StateFirstSave, ""},
		{"on", &dbo4ovdb.GitHubGrantDbo{
			InstallationID: 10, Repo: "alice/vault", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusActive,
			AutoSave: true, RepositoryID: 101, OwnerID: 7001, LastSavedAt: h.now, LastCommit: "deadbeef",
		}, connect4ovdb.StateOn, ""},
		{"problem", &dbo4ovdb.GitHubGrantDbo{
			InstallationID: 10, Repo: "alice/vault", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusBroken,
			LastFailure: dbo4ovdb.GitHubGrantFailureArchived, AutoSave: true, RepositoryID: 101, OwnerID: 7001,
		}, connect4ovdb.StateProblem, connect4ovdb.ReasonArchived},
		{"stopped", &dbo4ovdb.GitHubGrantDbo{
			InstallationID: 10, Repo: "alice/vault", Branch: "main", Status: dbo4ovdb.GitHubGrantStatusBroken,
			LastFailure: dbo4ovdb.GitHubGrantFailureOwnerChanged, AutoSave: false, RepositoryID: 101, OwnerID: 7001,
		}, connect4ovdb.StateStopped, connect4ovdb.ReasonOwnerChanged},
	} {
		t.Run("status_"+tc.name, func(t *testing.T) {
			writeGrant(tc.grant)
			for _, caller := range []struct {
				user      string
				canManage bool
			}{{"admin1", true}, {"member1", false}} {
				w := h.call(httpGetRepoSaving, http.MethodGet, "/v0/ovdb/repo_saving?spaceID=fam1", caller.user, nil)
				if w.Code != http.StatusOK {
					t.Fatalf("status %s/%s: %d %s", tc.name, caller.user, w.Code, w.Body.String())
				}
				var st connect4ovdb.Status
				_ = json.Unmarshal(w.Body.Bytes(), &st)
				if st.State != tc.wantState || st.CanManage != caller.canManage || st.Reason != tc.wantReason {
					t.Fatalf("status %s/%s = %+v", tc.name, caller.user, st)
				}
			}
		})
	}

	// Stop saving via HTTP endpoint (admin ok, member forbidden).
	wStopMember := h.call(httpPostStopRepoSaving, http.MethodPost, "/v0/ovdb/stop_repo_saving", "member1", map[string]any{"spaceID": "fam1"})
	if wStopMember.Code != http.StatusForbidden {
		t.Fatalf("member stop = %d", wStopMember.Code)
	}
	wStopAdmin := h.call(httpPostStopRepoSaving, http.MethodPost, "/v0/ovdb/stop_repo_saving", "admin1", map[string]any{"spaceID": "fam1"})
	if wStopAdmin.Code != http.StatusOK {
		t.Fatalf("admin stop = %d %s", wStopAdmin.Code, wStopAdmin.Body.String())
	}
}

func TestRepoSavingEndpoints_NotConfiguredAndUnverified(t *testing.T) {
	mockVerify(t)
	facade4ovdb.ConfigureRepoSaving(nil)

	endpoints := []struct {
		name    string
		handler http.HandlerFunc
		method  string
		target  string
		body    string
	}{
		{"status", httpGetRepoSaving, http.MethodGet, "/v0/ovdb/repo_saving?spaceID=fam1", ""},
		{"start", httpPostStartRepoSaving, http.MethodPost, "/v0/ovdb/start_repo_saving", `{"spaceID":"fam1"}`},
		{"complete", httpPostCompleteRepoSignIn, http.MethodPost, "/v0/ovdb/complete_repo_sign_in", `{"state":"s","code":"c"}`},
		{"choices", httpGetRepoChoices, http.MethodGet, "/v0/ovdb/repo_choices?spaceID=fam1&sessionID=s", ""},
		{"choose", httpPostChooseRepo, http.MethodPost, "/v0/ovdb/choose_repo", `{"spaceID":"fam1","sessionID":"s","repositoryID":"1"}`},
		{"stop", httpPostStopRepoSaving, http.MethodPost, "/v0/ovdb/stop_repo_saving", `{"spaceID":"fam1"}`},
	}

	// Not configured -> 503 with coded error "unknown".
	for _, ep := range endpoints {
		req := httptest.NewRequest(ep.method, ep.target, strings.NewReader(ep.body))
		w := httptest.NewRecorder()
		ep.handler(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s not configured: %d %s", ep.name, w.Code, w.Body.String())
		}
		if code, _ := decodeCodedError(t, w); code != string(connect4ovdb.ReasonUnknown) {
			t.Errorf("%s not configured code = %q", ep.name, code)
		}
	}

	// Validate() methods on request DTOs.
	for _, v := range []facade.Request{
		repoSavingSpaceRequest{},
		completeRepoSignInRequest{},
		chooseRepoRequest{},
	} {
		if err := v.Validate(); err != nil {
			t.Errorf("Validate %T = %v", v, err)
		}
	}

	// Unverified requests stop cleanly without writing a second body.
	reject := func(w http.ResponseWriter) (facade.ContextWithUser, error) {
		w.WriteHeader(http.StatusTeapot)
		return nil, errors.New("rejected")
	}
	verifyAuthenticatedRequestAndDecodeBody = func(w http.ResponseWriter, _ *http.Request, _ verify.RequestOptions, _ facade.Request) (facade.ContextWithUser, error) {
		return reject(w)
	}
	verifyRequestAndCreateUserContext = func(w http.ResponseWriter, _ *http.Request, _ verify.RequestOptions) (facade.ContextWithUser, error) {
		return reject(w)
	}
	for _, ep := range endpoints {
		req := httptest.NewRequest(ep.method, ep.target, strings.NewReader(ep.body))
		w := httptest.NewRecorder()
		ep.handler(w, req)
		if w.Code != http.StatusTeapot || w.Body.Len() != 0 {
			t.Errorf("%s unverified: %d %q", ep.name, w.Code, w.Body.String())
		}
	}
}
