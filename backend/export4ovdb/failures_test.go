package export4ovdb

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
)

var (
	testNow = time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	errTest = errors.New("unavailable")
)

func testRequest(key string) Request {
	return Request{ApplicationID: "a", ConnectionID: "c", SpaceID: "s", IdempotencyKey: key}
}

func testConnection() *connection4ovdb.Connection {
	return &connection4ovdb.Connection{
		ID: "c", ApplicationID: "a", InstallationID: 1, RepositoryID: 2, Owner: "o", Name: "r", Branch: "main",
		SpaceIDs: []string{"s"}, Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingReady},
	}
}

// failingStore fails or intercepts single operations.
type failingStore struct {
	fakeStore
	create  func(*Receipt) error
	updates int
	failAt  int // the update that fails
}

func (s *failingStore) CreateExport(ctx context.Context, r *Receipt) error {
	if s.create != nil {
		return s.create(r)
	}
	return s.fakeStore.CreateExport(ctx, r)
}

func (s *failingStore) UpdateExport(ctx context.Context, id string, update func(*Receipt) error) (*Receipt, error) {
	if s.updates++; s.updates == s.failAt {
		return nil, errTest
	}
	return s.fakeStore.UpdateExport(ctx, id, update)
}

type errorConnections struct{}

func (errorConnections) GetConnection(context.Context, string) (*connection4ovdb.Connection, error) {
	return nil, errTest
}

func newTestService(t *testing.T, store Store) *Service {
	return &Service{
		Connections: fakeConn{testConnection()}, Store: store, Reader: fakeReader{testSnapshot(t, "s")},
		Provider: fakeProvider{}, Now: func() time.Time { return testNow },
	}
}

func TestFailedExportCanBeReplaced(t *testing.T) {
	for _, state := range []State{StateFailed, StateClosedUnmerged} {
		store := &fakeStore{r: &Receipt{ID: "a:c:s", IdempotencyKey: "old", State: state}}
		got, err := newTestService(t, store).Start(t.Context(), testRequest("new"))
		if err != nil || got.State != StateReadyToMerge || !got.CreatedAt.Equal(testNow) || store.r.IdempotencyKey != "new" || store.r.State != StateReadyToMerge {
			t.Errorf("%s: export = %+v, stored = %+v, %v", state, got, store.r, err)
		}
	}
	store := &fakeStore{r: &Receipt{ID: "a:c:s", IdempotencyKey: "old", State: StateReadyToMerge}}
	if _, err := newTestService(t, store).Start(t.Context(), testRequest("new")); !errors.Is(err, ErrExportConflict) || store.r.IdempotencyKey != "old" {
		t.Errorf("an open export was replaced: %+v, %v", store.r, err)
	}
}

func TestFailedExportStaysReplaceableWithoutASnapshot(t *testing.T) {
	store := &fakeStore{r: &Receipt{ID: "a:c:s", IdempotencyKey: "old", State: StateFailed}}
	service := newTestService(t, store)
	service.Reader = errorReader{errTest}
	if _, err := service.Start(t.Context(), testRequest("new")); !errors.Is(err, errTest) || store.r.State != StateFailed {
		t.Fatalf("stored = %+v, %v", store.r, err)
	}
	service.Reader = fakeReader{testSnapshot(t, "s")}
	if _, err := service.Start(t.Context(), testRequest("another")); err != nil {
		t.Errorf("the next attempt failed: %v", err)
	}
}

// racingReader lets another request replace the export during the reading.
type racingReader struct {
	fakeReader
	race func()
}

func (r racingReader) ReadCompleteSpaceSnapshot(ctx context.Context, id string) (Snapshot, error) {
	r.race()
	return r.fakeReader.ReadCompleteSpaceSnapshot(ctx, id)
}

func TestOnlyOneRequestReplacesAFailedExport(t *testing.T) {
	store := &copyingStore{fakeStore{r: &Receipt{ID: "a:c:s", IdempotencyKey: "old", State: StateFailed}}}
	service := newTestService(t, store)
	service.Reader = racingReader{fakeReader{testSnapshot(t, "s")}, func() { store.r = &Receipt{ID: "a:c:s", IdempotencyKey: "winner", State: StateCreating} }}
	if _, err := service.Start(t.Context(), testRequest("loser")); !errors.Is(err, ErrExportConflict) || store.r.IdempotencyKey != "winner" {
		t.Errorf("stored = %+v, %v", store.r, err)
	}
}

// copyingStore returns copies, as a database does.
type copyingStore struct{ fakeStore }

func (s *copyingStore) GetByIdempotency(context.Context, string, string, string, string) (*Receipt, error) {
	found := *s.r
	return &found, nil
}

func TestConcurrentStartsReturnOneExport(t *testing.T) {
	store := &failingStore{}
	store.create = func(r *Receipt) error {
		store.r = &Receipt{ID: r.ID, IdempotencyKey: r.IdempotencyKey, State: StateCreating}
		return ErrExportConflict
	}
	if got, err := newTestService(t, store).Start(t.Context(), testRequest("k")); err != nil || got != store.r {
		t.Errorf("export = %+v, %v", got, err)
	}
	store = &failingStore{create: func(*Receipt) error { return errTest }}
	if _, err := newTestService(t, store).Start(t.Context(), testRequest("k")); !errors.Is(err, errTest) {
		t.Errorf("error = %v", err)
	}
}

func TestStartFailures(t *testing.T) {
	service := newTestService(t, &fakeStore{})
	if _, err := service.Start(t.Context(), Request{}); err == nil {
		t.Error("an empty request was accepted")
	}
	service.Reader = fakeReader{Snapshot{SpaceID: "s"}}
	if _, err := service.Start(t.Context(), testRequest("k")); err == nil {
		t.Error("an invalid snapshot was exported")
	}
	service.Connections = errorConnections{}
	if _, err := service.Start(t.Context(), testRequest("k")); !errors.Is(err, errTest) {
		t.Errorf("connection failure = %v", err)
	}
	if _, err := newTestService(t, &failingStore{failAt: 1}).Start(t.Context(), testRequest("k")); !errors.Is(err, errTest) {
		t.Errorf("an export that was not stored: %v", err)
	}
}

func TestRefreshFailures(t *testing.T) {
	if _, err := (&Service{}).Refresh(t.Context(), testRequest(""), "id"); !errors.Is(err, ErrSnapshotReaderUnavailable) {
		t.Errorf("no store: %v", err)
	}
	service := newTestService(t, &fakeStore{})
	for name, request := range map[string]Request{"no Space": {ApplicationID: "a", ConnectionID: "c"}, "unsafe Space": {ApplicationID: "a", ConnectionID: "c", SpaceID: "../s"}} {
		if _, err := service.Refresh(t.Context(), request, "id"); err == nil || errors.Is(err, ErrExportNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := service.Refresh(t.Context(), testRequest(""), "id"); !errors.Is(err, ErrExportNotFound) {
		t.Errorf("unknown export: %v", err)
	}
	store := &fakeStore{r: &Receipt{ID: "a:c:s", ApplicationID: "a", SpaceID: "s"}}
	if got, err := newTestService(t, store).Refresh(t.Context(), testRequest(""), "id"); err != nil || !got.UpdatedAt.Equal(testNow) {
		t.Errorf("refreshed = %+v, %v", got, err)
	}
}

// githubAPI answers requests in memory. Keys are a method and the end of a path;
// an empty reply is a failure.
type githubAPI struct {
	replies  map[string]string
	requests []string
}

func newGitHubAPI() *githubAPI {
	return &githubAPI{replies: map[string]string{
		"GET /repos/o/r":           `{"id":2,"private":true}`,
		"GET /git/ref/heads/main":  `{"object":{"sha":"base"}}`,
		"GET /git/commits/base":    `{"sha":"base","tree":{"sha":"tree"}}`,
		"GET /git/trees/tree":      `{"tree":[{"path":"README.md"}]}`,
		"POST /git/trees":          `{"sha":"new-tree"}`,
		"POST /git/commits":        `{"sha":"head"}`,
		"POST /git/refs":           `{"ref":"refs/heads/branch"}`,
		"POST /pulls":              `{"number":7}`,
		"DELETE ":                  `{}`,
		"GET /check-runs":          `{"total_count":0}`,
		"GET /pulls/7":             `{"state":"open","head":{"sha":"head"}}`,
		"GET /compare/base...done": `{"status":"behind"}`,
	}}
}

func (a *githubAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	request := r.Method + " " + r.URL.Path
	a.requests = append(a.requests, request)
	status, body := http.StatusNotFound, "{}"
	for key, reply := range a.replies {
		if method, path, _ := strings.Cut(key, " "); r.Method == method && strings.HasSuffix(r.URL.Path, path) && reply != "" {
			status, body = http.StatusOK, reply
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (a *githubAPI) provider(t *testing.T, baseURL string) *GitHubProvider {
	t.Helper()
	p, err := NewGitHubProvider(func(context.Context, int64, string, map[string]string) (string, error) { return "token", nil },
		&http.Client{Transport: a}, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (a *githubAPI) requested(prefix string) (count int) {
	for _, request := range a.requests {
		if strings.HasPrefix(request, prefix) {
			count++
		}
	}
	return count
}

// TestCreateExportStopsAtTheFirstFailure breaks each step in turn. No failed
// export may leave a pull request, or a branch that can be removed.
func TestCreateExportStopsAtTheFirstFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		request, reply string
		want           error
		deleted        int
	}{
		"repository":           {"GET /repos/o/r", "", nil, 0},
		"public repository":    {"GET /repos/o/r", `{"id":2}`, ErrExportDisconnected, 0},
		"another repository":   {"GET /repos/o/r", `{"id":3,"private":true}`, ErrExportDisconnected, 0},
		"base":                 {"GET /git/ref/heads/main", "", nil, 0},
		"empty base":           {"GET /git/ref/heads/main", `{}`, ErrExportConflict, 0},
		"base commit":          {"GET /git/commits/base", "", nil, 0},
		"base tree":            {"GET /git/trees/tree", "", nil, 0},
		"exported before":      {"GET /git/trees/tree", `{"tree":[{"path":"sneat/spaces/s/space.yaml"}]}`, ErrExportConflict, 0},
		"tree":                 {"POST /git/trees", "", nil, 0},
		"commit":               {"POST /git/commits", "", nil, 0},
		"commit without a SHA": {"POST /git/commits", `{}`, nil, 0},
		"branch":               {"POST /git/refs", "", nil, 0},
		"pull request":         {"POST /pulls", "", nil, 1},
	} {
		api := newGitHubAPI()
		api.replies[tc.request] = tc.reply
		_, err := api.provider(t, "").CreateExport(t.Context(), testConnection(), testSnapshot(t, "s"), "k")
		if err == nil || tc.want != nil && !errors.Is(err, tc.want) || api.requested("DELETE ") != tc.deleted {
			t.Errorf("%s: %v, %d branches deleted", name, err, api.requested("DELETE "))
		}
		if tc.request != "POST /pulls" && api.requested("POST /repos/o/r/pulls") != 0 {
			t.Errorf("%s: a pull request was opened", name)
		}
	}

	api := newGitHubAPI()
	api.replies["POST /pulls"], api.replies["DELETE "] = "", ""
	if _, err := api.provider(t, "").CreateExport(t.Context(), testConnection(), testSnapshot(t, "s"), "k"); err == nil || !strings.Contains(err.Error(), "cleanup export branch") {
		t.Errorf("a branch was left behind without a word: %v", err)
	}
	if _, err := api.provider(t, "").CreateExport(t.Context(), nil, testSnapshot(t, "s"), "k"); err == nil {
		t.Error("exported without a connection")
	}
	if _, err := api.provider(t, "http://[").CreateExport(t.Context(), testConnection(), testSnapshot(t, "s"), "k"); err == nil {
		t.Error("an invalid API address was used")
	}
}

// movingBase has another commit on the default branch from the second read on.
type movingBase struct{ *githubAPI }

func (a movingBase) RoundTrip(r *http.Request) (*http.Response, error) {
	if a.requested("GET /repos/o/r/git/ref/heads/main") == 1 {
		a.replies["GET /git/ref/heads/main"] = `{"object":{"sha":"moved"}}`
	}
	return a.githubAPI.RoundTrip(r)
}

func TestCreateExportNeedsAStableBase(t *testing.T) {
	api := newGitHubAPI()
	provider := api.provider(t, "")
	provider.Client = &http.Client{Transport: movingBase{api}}
	if _, err := provider.CreateExport(t.Context(), testConnection(), testSnapshot(t, "s"), "k"); !errors.Is(err, ErrExportConflict) || api.requested("POST /repos/o/r/git/refs") != 0 {
		t.Errorf("error = %v, requests = %v", err, api.requests)
	}
}

func TestOpenPullRequestIsKeptWhenItsChecksCannotBeRead(t *testing.T) {
	for _, checks := range []string{"", `{"total_count":0}`, `{"total_count":1,"check_runs":[{"head_sha":"other","status":"completed","conclusion":"success"}]}`} {
		api := newGitHubAPI()
		api.replies["GET /check-runs"] = checks
		got, err := api.provider(t, "").CreateExport(t.Context(), testConnection(), testSnapshot(t, "s"), "k")
		if err != nil || got.PRNumber != 7 || got.State != StateCreating || got.CheckedHeadSHA != "" {
			t.Errorf("checks %q: export = %+v, %v", checks, got, err)
		}
	}
}

func TestRefreshExportFailures(t *testing.T) {
	merged := func(commit string) string {
		return `{"state":"closed","merged":true,"merge_commit_sha":"` + commit + `","head":{"sha":"head"}}`
	}
	for name, tc := range map[string]struct {
		request, reply string
		want           error
	}{
		"default branch":          {"GET /git/ref/heads/main", "", nil},
		"default branch advanced": {"GET /git/ref/heads/main", `{"object":{"sha":"moved"}}`, ErrExportConflict},
		"no merge commit":         {"GET /pulls/7", merged(""), ErrExportConflict},
		"merge commit elsewhere":  {"GET /pulls/7", merged("other"), ErrExportConflict},
		"checks":                  {"GET /check-runs", "", nil},
	} {
		api := newGitHubAPI()
		api.replies[tc.request] = tc.reply
		receipt := &Receipt{InstallationID: 1, RepositoryID: 2, Owner: "o", Repository: "r", Branch: "main", PRNumber: 7, BaseHeadSHA: "base", ExportHeadSHA: "head"}
		if _, err := api.provider(t, "").RefreshExport(t.Context(), receipt); err == nil || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	api := newGitHubAPI()
	if _, err := api.provider(t, "").RefreshExport(t.Context(), &Receipt{InstallationID: 1}); err == nil || len(api.requests) != 0 {
		t.Errorf("no repository: %v", err)
	}
}

func TestSnapshotEdgeCases(t *testing.T) {
	broken := Document{Exists: true, Fields: map[string]any{"title": "\xff"}}
	if _, err := BuildCompleteSpaceSnapshot("s", broken, testNow); err == nil {
		t.Error("text that YAML cannot hold was exported")
	}
	empty := Document{Exists: true, Collections: map[string]map[string]Document{"items": {}}}
	snapshot, err := BuildCompleteSpaceSnapshot("s", empty, testNow)
	if err != nil || !strings.Contains(string(snapshot.Files[0].Content), "items: {}") {
		t.Errorf("snapshot = %s, %v", snapshot.Files, err)
	}
	if got := safeBranch("a.b/c", "k"); !strings.HasPrefix(got, "a-b-c-") {
		t.Errorf("branch = %q", got)
	}
}
