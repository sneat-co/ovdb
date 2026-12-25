package onboarding4ovdb

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
)

var errTest = errors.New("unavailable")

const (
	onboardBranch = "openvaultdb/onboard-conn-1"
	pullPath      = "GET /pulls/7"
	listPath      = "GET /pulls"
	mainPath      = "GET /git/ref/heads/main"
	branchPath    = "GET /git/ref/heads/" + onboardBranch
	failure       = "!" // a reply that fails
	offline       = "?" // no reply
)

// fakeGitHub answers for octo/vault in memory. Keys of replies are a method and a
// path in the repository; a missing one is not found. A reply may be a list of
// []string, which are given in turn and the last one ever after.
type fakeGitHub struct {
	replies  map[string][]string
	contents map[string]map[string]string // by commit and path
	requests []string
}

func pull(state, more string) string {
	return `{"number":7,"state":"` + state + `","html_url":"https://github.test/7","head":{"ref":"` + onboardBranch + `","sha":"head"},"base":{"ref":"main","repo":{"id":99}}` + more + `}`
}

func head(sha string) string { return `{"object":{"sha":"` + sha + `"}}` }

func check(conclusion string) string {
	return `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"` + conclusion + `"}]}`
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	profile, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	managed := map[string]string{}
	var changed []map[string]string
	for _, file := range profile {
		managed[file.Path] = file.Content
		changed = append(changed, map[string]string{"filename": file.Path})
	}
	files, _ := json.Marshal(changed)
	return &fakeGitHub{
		contents: map[string]map[string]string{"head": managed},
		replies: map[string][]string{
			"GET ":                         {`{"id":99,"name":"vault","private":true,"default_branch":"main","owner":{"login":"octo"}}`},
			mainPath:                       {head("base")},
			"GET /git/commits/base":        {`{"tree":{"sha":"tree"}}`},
			"POST /git/trees":              {`{"sha":"new-tree"}`},
			"POST /git/commits":            {`{"sha":"head"}`},
			"POST /git/refs":               {`{}`},
			"POST /pulls":                  {pull("open", "")},
			listPath:                       {`[]`},
			pullPath:                       {pull("open", "")},
			"GET /pulls/7/files":           {string(files)},
			"GET /commits/head":            {`{"parents":[{"sha":"base"}],"files":` + string(files) + `}`},
			"GET /commits/head/check-runs": {check("success")},
			"GET /commits/base/check-runs": {check("success")},
		},
	}
}

func (g *fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	path := strings.TrimPrefix(r.URL.Path, "/repos/octo/vault")
	request := r.Method + " " + path
	g.requests = append(g.requests, request)
	status, body := http.StatusNotFound, `{}`
	if file, ok := strings.CutPrefix(path, "/contents/"); ok {
		if content, found := g.contents[r.URL.Query().Get("ref")][file]; found {
			status, body = http.StatusOK, fmt.Sprintf(`{"type":"file","encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(content)))
			if strings.HasPrefix(content, "raw:") {
				body = content[len("raw:"):]
			}
		}
	} else if replies := g.replies[request]; len(replies) != 0 {
		status, body = http.StatusOK, replies[0]
		if len(replies) > 1 {
			g.replies[request] = replies[1:]
		}
	}
	header := http.Header{}
	if body == offline {
		return nil, errTest
	}
	if body == failure {
		status, body = http.StatusInternalServerError, `{}`
	}
	if next, rest, paged := strings.Cut(body, "|"); paged { // "<next page>|<body>"
		header.Set("Link", `<https://api.github.com/x?page=`+next+`>; rel="next"`)
		body = rest
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (g *fakeGitHub) requested(request string) (count int) {
	for _, r := range g.requests {
		if r == request {
			count++
		}
	}
	return count
}

func (g *fakeGitHub) provider(t *testing.T) *GitHubProvider {
	t.Helper()
	provider, err := NewGitHubProvider(new(recordingMinter), &http.Client{Transport: g}, "")
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func testOpenRequest() OpenRequest {
	return OpenRequest{ConnectionID: "conn-1", Branch: onboardBranch, InstallationID: 42, Owner: "octo", Repository: "vault",
		InGitDBCLIVersion: InGitDBCLIVersion, ExpectedRepositoryID: 99, ExpectedBaseHeadSHA: "base"}
}

func testStatusRequest() StatusRequest {
	return StatusRequest{InstallationID: 42, Owner: "octo", Repository: "vault", ExpectedRepositoryID: 99, DefaultBranch: "main",
		Branch: onboardBranch, PRNumber: 7, ExpectedPRHeadSHA: "head", InGitDBCLIVersion: InGitDBCLIVersion}
}

type failingMinter struct{}

func (failingMinter) InstallationTokenForPermissions(context.Context, int64, string, token4ovdb.InstallationPermissions) (string, error) {
	return "", errTest
}

func TestProviderNeedsAToken(t *testing.T) {
	provider, err := NewGitHubProvider(failingMinter{}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	_, errInspect := provider.InspectRepository(t.Context(), 42, "octo", "vault")
	_, errOpen := provider.OpenPullRequest(t.Context(), testOpenRequest())
	_, errRefresh := provider.RefreshOnboarding(t.Context(), testStatusRequest())
	for what, err := range map[string]error{"inspect": errInspect, "open": errOpen, "refresh": errRefresh} {
		if !errors.Is(err, errTest) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if provider, err = NewGitHubProvider(new(recordingMinter), nil, "http://["); err != nil {
		t.Fatal(err)
	}
	if _, err = provider.InspectRepository(t.Context(), 42, "octo", "vault"); err == nil {
		t.Error("an invalid API address was used")
	}
}

// TestOpenPullRequestFailures breaks each step. No failure before the last step
// opens a pull request, and a branch without one is removed.
func TestOpenPullRequestFailures(t *testing.T) {
	recover := func(g *fakeGitHub) { g.replies[branchPath] = []string{head("head")} }
	reply := func(request string, replies ...string) func(*fakeGitHub) {
		return func(g *fakeGitHub) { g.replies[request] = replies }
	}
	recoverWith := func(request, body string) func(*fakeGitHub) {
		return func(g *fakeGitHub) { recover(g); g.replies[request] = []string{body} }
	}
	for name, tc := range map[string]struct {
		edit func(*fakeGitHub)
		want error
	}{
		"repository":         {reply("GET ", failure), nil},
		"another repository": {reply("GET ", `{"id":98,"private":true,"default_branch":"main"}`), nil},
		"unusable default branch": {func(g *fakeGitHub) {
			g.replies["GET "] = []string{`{"id":99,"private":true,"default_branch":" "}`}
			g.replies["GET /git/ref/heads/ "] = []string{head("base")}
		}, nil},
		"network":              {reply(mainPath, offline), errTest},
		"default branch":       {reply(mainPath, failure), nil},
		"default branch moved": {reply(mainPath, head("other")), ErrDefaultBranchMoved},
		"managed file": {func(g *fakeGitHub) {
			g.contents["base"] = map[string]string{".ingitdb/settings.yaml": "raw:" + failure}
		}, nil},
		"onboarding branch":        {reply(branchPath, failure), nil},
		"base commit":              {reply("GET /git/commits/base", failure), nil},
		"base commit without tree": {reply("GET /git/commits/base", `{}`), nil},
		"tree":                     {reply("POST /git/trees", failure), nil},
		"commit":                   {reply("POST /git/commits", failure), nil},
		"commit without SHA":       {reply("POST /git/commits", `{}`), nil},
		"second read of default":   {reply(mainPath, head("base"), failure), nil},
		"default moved meanwhile":  {reply(mainPath, head("base"), head("other")), ErrDefaultBranchMoved},
		"new branch":               {reply("POST /git/refs", failure), nil},

		"existing branch without SHA":    {reply(branchPath, `{}`), ErrOnboardingBranchExists},
		"existing branch of another use": {reply(branchPath, head("base")), ErrOnboardingBranchExists},
		"pull requests":                  {recoverWith(listPath, failure), nil},
		"two pull requests":              {recoverWith(listPath, "["+pull("open", "")+","+pull("closed", "")+"]"), nil},
		"pull request of another head":   {recoverWith(listPath, "["+strings.Replace(pull("open", ""), `"head"}`, `"other"}`, 1)+"]"), ErrOnboardingBranchExists},
		"existing commit":                {recoverWith("GET /commits/head", failure), nil},
		"existing commit of another":     {recoverWith("GET /commits/head", `{"parents":[{"sha":"other"}]}`), ErrOnboardingBranchExists},
		"existing commit without files":  {recoverWith("GET /commits/head", `{"parents":[{"sha":"base"}]}`), ErrOnboardingBranchExists},
		"existing commit of other files": {recoverWith("GET /commits/head", `{"parents":[{"sha":"base"}],"files":[{"filename":"README.md"}]}`), ErrOnboardingBranchExists},
	} {
		g := newFakeGitHub(t)
		tc.edit(g)
		if got, err := g.provider(t).OpenPullRequest(t.Context(), testOpenRequest()); err == nil || tc.want != nil && !errors.Is(err, tc.want) || g.requested("POST /pulls") != 0 {
			t.Errorf("%s: opened %+v, %v", name, got, err)
		}
	}

	if _, err := newFakeGitHub(t).provider(t).OpenPullRequest(t.Context(), OpenRequest{}); err == nil {
		t.Error("an empty request was accepted")
	}
	for name, deletion := range map[string]string{"removed": `{}`, "left": failure} {
		g := newFakeGitHub(t)
		g.replies["POST /pulls"] = []string{failure}
		g.replies["DELETE /git/refs/heads/"+onboardBranch] = []string{deletion}
		_, err := g.provider(t).OpenPullRequest(t.Context(), testOpenRequest())
		if err == nil || strings.Contains(err.Error(), "cleanup") != (name == "left") || g.requested("DELETE /git/refs/heads/"+onboardBranch) != 1 {
			t.Errorf("branch %s: %v", name, err)
		}
	}
	g := newFakeGitHub(t)
	recover(g)
	g.replies["POST /pulls"] = []string{failure}
	if _, err := g.provider(t).OpenPullRequest(t.Context(), testOpenRequest()); err == nil || g.requested("DELETE /git/refs/heads/"+onboardBranch) != 0 {
		t.Errorf("recovered branch: %v, requests %v", err, g.requests)
	}
}

func TestOpenPullRequestFindsEarlierWork(t *testing.T) {
	g := newFakeGitHub(t)
	g.contents["base"] = g.contents["head"]
	if got, err := g.provider(t).OpenPullRequest(t.Context(), testOpenRequest()); err != nil || !got.AlreadyExists || got.PRNumber != 0 {
		t.Errorf("profile on the default branch: %+v, %v", got, err)
	}
	g = newFakeGitHub(t)
	g.replies[branchPath] = []string{head("head")}
	g.replies[listPath] = []string{"[" + pull("open", "") + "]"}
	if got, err := g.provider(t).OpenPullRequest(t.Context(), testOpenRequest()); err != nil || got.PRNumber != 7 || got.HeadSHA != "head" || g.requested("POST /pulls") != 0 {
		t.Errorf("existing pull request: %+v, %v", got, err)
	}
}

func TestManagedFilesMustBeReadableFiles(t *testing.T) {
	for name, body := range map[string]string{"directory": `[{"type":"file"}]`, "link": `{"type":"symlink"}`, "unknown encoding": `{"type":"file","encoding":"x","content":"x"}`} {
		g := newFakeGitHub(t)
		g.contents["base"] = map[string]string{".ingitdb/settings.yaml": "raw:" + body}
		if got, err := g.provider(t).OpenPullRequest(t.Context(), testOpenRequest()); err == nil {
			t.Errorf("%s: opened %+v", name, got)
		}
	}
}

func TestRefreshOnboardingFailures(t *testing.T) {
	reply := func(request string, replies ...string) func(*fakeGitHub, *StatusRequest) {
		return func(g *fakeGitHub, _ *StatusRequest) { g.replies[request] = replies }
	}
	merged := pull("closed", `,"merged":true,"merge_commit_sha":"merge"`)
	mergedWith := func(edit func(*fakeGitHub)) func(*fakeGitHub, *StatusRequest) {
		return func(g *fakeGitHub, _ *StatusRequest) {
			g.contents["base"] = g.contents["head"]
			g.replies[pullPath] = []string{merged}
			edit(g)
		}
	}
	for name, tc := range map[string]struct {
		edit func(*fakeGitHub, *StatusRequest)
		want error
	}{
		"request":                    {func(_ *fakeGitHub, r *StatusRequest) { r.InstallationID = 0 }, nil},
		"unusable default branch":    {func(_ *fakeGitHub, r *StatusRequest) { r.DefaultBranch = "a\nb" }, nil},
		"repository":                 {reply("GET ", failure), nil},
		"public repository":          {reply("GET ", `{"id":99,"default_branch":"main"}`), ErrRepositoryDisconnected},
		"another repository":         {reply("GET ", `{"id":98,"private":true,"default_branch":"main"}`), ErrRepositoryDisconnected},
		"another default branch":     {func(_ *fakeGitHub, r *StatusRequest) { r.DefaultBranch = "trunk" }, nil},
		"pull request":               {reply(pullPath, failure), nil},
		"listing":                    {func(g *fakeGitHub, r *StatusRequest) { r.PRNumber = 0; g.replies[listPath] = []string{failure} }, nil},
		"pull request of a branch":   {reply(pullPath, strings.Replace(pull("open", ""), onboardBranch, "other", 1)), nil},
		"pull request to another":    {reply(pullPath, strings.Replace(pull("open", ""), "99", "98", 1)), nil},
		"pull request without head":  {reply(pullPath, strings.Replace(pull("open", ""), `"head"}`, `""}`, 1)), nil},
		"moved head":                 {func(_ *fakeGitHub, r *StatusRequest) { r.ExpectedPRHeadSHA = "other" }, ErrPullRequestHeadMoved},
		"incomplete pull request":    {func(g *fakeGitHub, _ *StatusRequest) { delete(g.contents["head"], ".ingitdb/settings.yaml") }, nil},
		"unreadable file":            {func(g *fakeGitHub, _ *StatusRequest) { g.contents["head"][".ingitdb/settings.yaml"] = "raw:" + failure }, nil},
		"changed files":              {reply("GET /pulls/7/files", failure), nil},
		"unexpected file on page 2":  {reply("GET /pulls/7/files", `2|[{"filename":".ingitdb/settings.yaml"}]`, `[{"filename":"README.md"}]`), nil},
		"no changed files":           {reply("GET /pulls/7/files", `[]`), nil},
		"checks":                     {reply("GET /commits/head/check-runs", failure), nil},
		"second read":                {reply(pullPath, pull("open", ""), failure), nil},
		"moved during the checks":    {reply(pullPath, pull("open", ""), strings.Replace(pull("open", ""), `"head"}`, `"new"}`, 1)), ErrPullRequestHeadMoved},
		"merge without a commit":     {mergedWith(func(g *fakeGitHub) { g.replies[pullPath] = []string{pull("closed", `,"merged":true`)} }), nil},
		"merged profile incomplete":  {mergedWith(func(g *fakeGitHub) { delete(g.contents, "base") }), nil},
		"checks after the merge":     {mergedWith(func(g *fakeGitHub) { g.replies["GET /commits/base/check-runs"] = []string{failure} }), nil},
		"default head after merging": {mergedWith(func(g *fakeGitHub) { g.replies[mainPath] = []string{head("base"), failure} }), nil},
		"no default head any more":   {mergedWith(func(g *fakeGitHub) { g.replies[mainPath] = []string{head("base"), `{}`} }), ErrRepositoryIsEmpty},
		"preexisting profile": {func(g *fakeGitHub, r *StatusRequest) {
			r.PRNumber = 0
			g.contents["base"] = map[string]string{".ingitdb/settings.yaml": "raw:" + failure}
		}, nil},
	} {
		g, request := newFakeGitHub(t), testStatusRequest()
		tc.edit(g, &request)
		if got, err := g.provider(t).RefreshOnboarding(t.Context(), request); err == nil || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: status %+v, %v", name, got, err)
		}
	}
}

func TestRefreshOnboardingStates(t *testing.T) {
	merged := pull("closed", `,"merged":true,"merge_commit_sha":"merge"`)
	for name, tc := range map[string]struct {
		edit func(*fakeGitHub, *StatusRequest)
		want StatusResult
	}{
		"closed": {
			func(g *fakeGitHub, _ *StatusRequest) { g.replies[pullPath] = []string{pull("closed", "")} },
			StatusResult{State: connection4ovdb.OnboardingClosedUnmerged, DefaultHeadSHA: "base", PRNumber: 7, PRURL: "https://github.test/7", PRHeadSHA: "head"},
		},
		"nothing yet": {
			func(_ *fakeGitHub, r *StatusRequest) { r.PRNumber, r.ExpectedPRHeadSHA = 0, "" },
			StatusResult{State: connection4ovdb.OnboardingPending, DefaultHeadSHA: "base"},
		},
		"default branch moved after the merge": {
			func(g *fakeGitHub, _ *StatusRequest) {
				g.contents["base"] = g.contents["head"]
				g.replies[pullPath] = []string{merged}
				g.replies[mainPath] = []string{head("base"), head("newer")}
			},
			StatusResult{State: connection4ovdb.OnboardingValidating, DefaultHeadSHA: "newer", PRNumber: 7, PRURL: "https://github.test/7", PRHeadSHA: "head", MergeCommitSHA: "merge"},
		},
		// GitHub does not tell in a list whether a pull request is merged.
		"merged and found by its branch": {
			func(g *fakeGitHub, r *StatusRequest) {
				r.PRNumber, r.ExpectedPRHeadSHA = 0, ""
				g.contents["base"] = g.contents["head"]
				g.replies[listPath] = []string{"[" + pull("closed", `,"merge_commit_sha":"merge"`) + "]"}
				g.replies[pullPath] = []string{merged}
			},
			StatusResult{State: connection4ovdb.OnboardingReady, DefaultHeadSHA: "base", PRNumber: 7, PRURL: "https://github.test/7", PRHeadSHA: "head", MergeCommitSHA: "merge",
				CheckConclusion: connection4ovdb.CheckSuccess, CheckedHeadSHA: "base"},
		},
	} {
		g, request := newFakeGitHub(t), testStatusRequest()
		tc.edit(g, &request)
		if got, err := g.provider(t).RefreshOnboarding(t.Context(), request); err != nil || got != tc.want {
			t.Errorf("%s:\n got %+v, %v\nwant %+v", name, got, err, tc.want)
		}
	}
}

// brokenStore fails or alters what a service stores.
type brokenStore struct {
	memorySessions
	memoryConnections
	createErr, ensureErr error
	session              func(*connection4ovdb.Session)
	updates, failUpdate  int
	beforeUpdate         func(*connection4ovdb.Connection)
}

func (s *brokenStore) CreateSession(ctx context.Context, session *connection4ovdb.Session) error {
	if s.createErr != nil {
		return s.createErr
	}
	return s.memorySessions.CreateSession(ctx, session)
}

func (s *brokenStore) ConsumeSession(ctx context.Context, id string, nonceHash []byte, applicationID, userID string, now time.Time) (*connection4ovdb.Session, error) {
	session, err := s.memorySessions.ConsumeSession(ctx, id, nonceHash, applicationID, userID, now)
	if err == nil && s.session != nil {
		s.session(session)
	}
	return session, err
}

func (s *brokenStore) EnsureConnection(ctx context.Context, candidate *connection4ovdb.Connection) (*connection4ovdb.Connection, bool, error) {
	if s.ensureErr != nil {
		return nil, false, s.ensureErr
	}
	return s.memoryConnections.EnsureConnection(ctx, candidate)
}

func (s *brokenStore) UpdateConnection(ctx context.Context, id string, update func(*connection4ovdb.Connection) error) (*connection4ovdb.Connection, error) {
	if s.updates++; s.updates == s.failUpdate {
		return nil, errTest
	}
	return s.memoryConnections.UpdateConnection(ctx, id, func(connection *connection4ovdb.Connection) error {
		if s.beforeUpdate != nil {
			s.beforeUpdate(connection)
		}
		return update(connection)
	})
}

func newBrokenService(t *testing.T, verifier InstallationVerifier, provider *fakeOnboarder) (*Service, *brokenStore) {
	t.Helper()
	store := new(brokenStore)
	service, err := NewService(store, store, verifier, provider, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	service.AuthorizeSpaceAdmin = func(context.Context, string, string) error { return nil }
	return service, store
}

func complete(t *testing.T, service *Service) (*connection4ovdb.Connection, error) {
	t.Helper()
	started := startTestSession(t, service)
	return service.Complete(t.Context(), CompleteRequest{ApplicationID: "sneat.app", UserID: "user-1", State: started.State, OAuthCode: "oauth-code"})
}

func TestStartFailuresOfTheStore(t *testing.T) {
	service, store := newBrokenService(t, new(fakeVerifier), new(fakeOnboarder))
	request := StartRequest{ApplicationID: "sneat.app", UserID: "user-1", SpaceID: "space-1"}
	store.createErr = errTest
	if _, err := service.Start(t.Context(), request); !errors.Is(err, errTest) {
		t.Errorf("start = %v", err)
	}
	service.now = func() time.Time { return time.Time{} }
	if _, err := service.Start(t.Context(), request); err == nil || errors.Is(err, errTest) {
		t.Errorf("an invalid session reached the store: %v", err)
	}
}

func TestCompleteFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*Service, *brokenStore, *fakeOnboarder)
		want error
	}{
		"broken session": {func(_ *Service, s *brokenStore, _ *fakeOnboarder) {
			s.session = func(session *connection4ovdb.Session) { session.SpaceID = "" }
		}, nil},
		"former admin": {func(s *Service, _ *brokenStore, _ *fakeOnboarder) {
			s.AuthorizeSpaceAdmin = func(context.Context, string, string) error { return errTest }
		}, errTest},
		"connection":      {func(_ *Service, s *brokenStore, _ *fakeOnboarder) { s.ensureErr = errTest }, errTest},
		"receipt":         {func(_ *Service, s *brokenStore, _ *fakeOnboarder) { s.failUpdate = 1 }, errTest},
		"failure's state": {func(_ *Service, s *brokenStore, p *fakeOnboarder) { s.failUpdate, p.openErr = 1, errors.New("refused") }, errTest},
	} {
		provider := new(fakeOnboarder)
		service, store := newBrokenService(t, new(fakeVerifier), provider)
		tc.edit(service, store, provider)
		if _, err := complete(t, service); err == nil || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	service, _ := newBrokenService(t, new(resolvingVerifier), new(fakeOnboarder))
	if _, err := complete(t, service); err == nil {
		t.Error("an unresolved repository was connected")
	}
	service, _ = newBrokenService(t, new(fakeVerifier), new(fakeOnboarder))
	service.provider = namelessRepository{new(fakeOnboarder)}
	if _, err := complete(t, service); err == nil {
		t.Error("a repository without a name was connected")
	}
}

type namelessRepository struct{ *fakeOnboarder }

func (namelessRepository) InspectRepository(context.Context, int64, string, string) (RepositoryReceipt, error) {
	return RepositoryReceipt{RepositoryID: 99, Owner: "octo", DefaultBranch: "main", BaseHeadSHA: "base-sha"}, nil
}

type preexistingProfile struct{ *fakeOnboarder }

func (preexistingProfile) OpenPullRequest(context.Context, OpenRequest) (OpenResult, error) {
	return OpenResult{RepositoryID: 99, Branch: "b", BaseHeadSHA: "base-sha", AlreadyExists: true}, nil
}

func TestCompleteWithAnInstalledProfile(t *testing.T) {
	service, _ := newBrokenService(t, new(fakeVerifier), new(fakeOnboarder))
	service.provider = preexistingProfile{new(fakeOnboarder)}
	got, err := complete(t, service)
	if err != nil || !got.Onboarding.ProfilePreexisting || got.Onboarding.State != connection4ovdb.OnboardingPending {
		t.Errorf("connection = %+v, %v", got, err)
	}
}

func TestRetryThatCannotBeStored(t *testing.T) {
	provider := &fakeOnboarder{openErr: errors.New("refused")}
	service, store := newBrokenService(t, new(fakeVerifier), provider)
	if _, err := complete(t, service); err == nil {
		t.Fatal("onboarding did not fail")
	}
	store.failUpdate = store.updates + 1
	if _, err := complete(t, service); !errors.Is(err, errTest) || provider.openCalls != 1 {
		t.Errorf("retry = %v after %d calls", err, provider.openCalls)
	}
}

func TestRefreshStoresOnlyWhatStillApplies(t *testing.T) {
	provider := new(fakeOnboarder)
	service, store := newBrokenService(t, new(fakeVerifier), provider)
	connected, err := complete(t, service)
	if err != nil {
		t.Fatal(err)
	}
	request := RefreshRequest{ApplicationID: "sneat.app", SpaceID: connected.SpaceIDs[0]}
	provider.status = StatusResult{State: connection4ovdb.OnboardingClosedUnmerged, PRNumber: connected.Onboarding.PRNumber, PRHeadSHA: connected.Onboarding.PRHeadSHA}

	store.beforeUpdate = func(c *connection4ovdb.Connection) { c.Branch = "trunk" }
	if _, err = service.Refresh(t.Context(), request); err == nil {
		t.Error("the status of another branch was stored")
	}
	store.beforeUpdate = func(c *connection4ovdb.Connection) { c.Onboarding.PRHeadSHA = "newer" }
	if _, err = service.Refresh(t.Context(), request); !errors.Is(err, ErrPullRequestHeadMoved) {
		t.Errorf("a newer head: %v", err)
	}
	store.beforeUpdate = nil
	got, err := service.Refresh(t.Context(), request)
	if err != nil || got.Onboarding.State != connection4ovdb.OnboardingClosedUnmerged || got.Onboarding.CompletedAt.IsZero() {
		t.Errorf("refreshed = %+v, %v", got, err)
	}
	if err = store.PutConnection(t.Context(), &connection4ovdb.Connection{ID: got.ID, ApplicationID: "sneat.app", SpaceIDs: got.SpaceIDs}); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Refresh(t.Context(), request); err == nil {
		t.Error("a broken connection was refreshed")
	}
}
