package demo4ovdb

import (
	"context"
	"errors"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/sneat-core-modules/spaceus/facade4spaceus"
	"github.com/sneat-co/sneat-core-modules/userus/dbo4userus"
	"github.com/sneat-co/sneat-ext-contracts/contactus/contactusmodels/briefs4contactus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

const testSessionID = "session-0000000001"

var (
	testNow = time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	errTest = errors.New("unavailable")
)

// cloudflare answers requests in memory. Keys of replies are a method and the end
// of a path; a reply is the body, or "!" for a failed request.
type cloudflare struct {
	replies  map[string]string
	requests []string
}

const testHost = "ovdb-demo-" + testSessionID + ".openvaultdb.com"

func newCloudflare() *cloudflare {
	return &cloudflare{replies: map[string]string{
		"POST /workers/routes": `{"success":true,"result":{"id":"route"}}`,
		"POST /cfd_tunnel":     `{"success":true,"result":{"id":"tunnel"}}`,
		"POST /dns_records":    `{"success":true,"result":{"id":"dns"}}`,
		"PUT /configurations":  `{"success":true}`,
		"GET /token":           `{"success":true,"result":"connector"}`,
		"GET /cfd_tunnel":      `{"success":true,"result":[{"id":"tunnel","name":"ovdb-demo-` + testSessionID + `"}],"result_info":{"total_pages":1,"total_count":1}}`,
		"GET /dns_records":     `{"success":true,"result":[{"id":"dns","name":"` + testHost + `","content":"tunnel.cfargotunnel.com"}],"result_info":{"total_pages":1,"total_count":1}}`,
		"GET /workers/routes":  `{"success":true,"result":[{"id":"route","pattern":"` + testHost + `/*","script":"demo-worker"}]}`,
	}}
}

func (c *cloudflare) RoundTrip(r *http.Request) (*http.Response, error) {
	c.requests = append(c.requests, r.Method+" "+r.URL.Path)
	body := `{"success":true}` // deletions
	for key, reply := range c.replies {
		method, path, _ := strings.Cut(key, " ")
		if r.Method == method && strings.HasSuffix(r.URL.Path, path) {
			body = reply
		}
	}
	switch body {
	case "!":
		return nil, errTest
	case "cut":
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(errTest))}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func (c *cloudflare) provisioner(t *testing.T) *CloudflareTunnelProvisioner {
	t.Helper()
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{
		AccountID: "account", ZoneID: "zone", APIToken: "secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com",
		HTTPClient: &http.Client{Transport: c},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCloudflareNeedsAWholeConfiguration(t *testing.T) {
	if _, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account"}); err == nil {
		t.Error("an incomplete configuration was accepted")
	}
}

func TestDefaultClientsAreBoundedAndIgnoreRedirects(t *testing.T) {
	for _, client := range []*http.Client{withoutRedirects(nil), withoutRedirects(&http.Client{Timeout: time.Second})} {
		if client.Timeout == 0 || !errors.Is(client.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
			t.Errorf("client = %+v", client)
		}
	}
}

// TestProvisionFailureRemovesWhatWasCreated breaks each step of the provisioning
// in turn.
func TestProvisionFailureRemovesWhatWasCreated(t *testing.T) {
	deletions := []string{"DELETE /zones/zone/dns_records/dns", "DELETE /accounts/account/cfd_tunnel/tunnel", "DELETE /zones/zone/workers/routes/route"}
	route, routeAndTunnel, all := deletions[2:], deletions[1:], deletions
	for _, tc := range []struct {
		name, request, reply string
		failPersist          int // which call of the persistence callback fails
		deleted              []string
	}{
		{"route", "POST /workers/routes", "!", 0, nil},
		{"route without an ID", "POST /workers/routes", `{"success":true,"result":{}}`, 0, nil},
		{"tunnel stored", "", "", 2, routeAndTunnel},
		{"tunnel configuration", "PUT /configurations", `{"success":false}`, 0, routeAndTunnel},
		{"DNS", "POST /dns_records", "cut", 0, routeAndTunnel},
		{"DNS stored", "", "", 3, all},
		{"token", "GET /token", "!", 0, all},
		{"empty token", "GET /token", `{"success":true,"result":" "}`, 0, all},
		{"tunnel", "POST /cfd_tunnel", "not JSON", 0, route},
	} {
		api := newCloudflare()
		if tc.request != "" {
			api.replies[tc.request] = tc.reply
		}
		persisted := 0
		_, _, err := api.provisioner(t).Provision(t.Context(), Session{ID: testSessionID, LocalPort: 1}, "origin", func(Resources) error {
			if persisted++; persisted == tc.failPersist {
				return errTest
			}
			return nil
		})
		if err == nil || errors.Is(err, ErrUncertainCloudflareResources) {
			t.Errorf("%s: error = %v", tc.name, err)
		}
		all := strings.Join(api.requests, "\n") + "\n"
		for _, deletion := range deletions {
			want := false
			for _, expected := range tc.deleted {
				want = want || expected == deletion
			}
			if got := strings.Contains(all, strings.Replace(deletion, " ", " /client/v4", 1)+"\n"); got != want {
				t.Errorf("%s: %s requested: %v", tc.name, deletion, got)
			}
		}
	}
}

func TestProvisionRejectsAnInvalidSession(t *testing.T) {
	api := newCloudflare()
	if _, _, err := api.provisioner(t).Provision(t.Context(), Session{ID: "../escape", LocalPort: 1}, "origin", func(Resources) error { return nil }); err == nil || len(api.requests) != 0 {
		t.Errorf("error = %v, requests = %v", err, api.requests)
	}
}

func TestReconcileRefusesDoubt(t *testing.T) {
	list := func(items string) string {
		return `{"success":true,"result":[` + items + `],"result_info":{"total_pages":1,"total_count":` + string(rune('0'+strings.Count(items, `"id"`))) + `}}`
	}
	tunnel := `{"id":"tunnel","name":"ovdb-demo-` + testSessionID + `"}`
	dns := `{"id":"dns","name":"` + testHost + `","content":"tunnel.cfargotunnel.com"}`
	route := `{"id":"route","pattern":"` + testHost + `/*","script":"demo-worker"}`
	for name, tc := range map[string]struct{ request, reply string }{
		"no tunnel list":        {"GET /cfd_tunnel", "!"},
		"malformed tunnels":     {"GET /cfd_tunnel", `{"success":true,"result":"none"}`},
		"two tunnels":           {"GET /cfd_tunnel", list(tunnel + "," + tunnel)},
		"no DNS list":           {"GET /dns_records", "!"},
		"malformed DNS":         {"GET /dns_records", `{"success":true,"result":"none"}`},
		"incomplete DNS":        {"GET /dns_records", `{"success":true,"result":[],"result_info":{"total_pages":2,"total_count":2}}`},
		"DNS of another tunnel": {"GET /dns_records", list(strings.Replace(dns, "tunnel.", "other.", 1))},
		"two DNS records":       {"GET /dns_records", list(dns + "," + dns)},
		"no route list":         {"GET /workers/routes", "!"},
		"malformed routes":      {"GET /workers/routes", `{"success":true,"result":"none"}`},
		"oversized routes":      {"GET /workers/routes", strings.Repeat(" ", 1<<20) + list(route)},
		"route of another":      {"GET /workers/routes", list(strings.Replace(route, "demo-worker", "other", 1))},
		"two routes":            {"GET /workers/routes", list(route + "," + route)},
	} {
		api := newCloudflare()
		api.replies[tc.request] = tc.reply
		if got, err := api.provisioner(t).Reconcile(t.Context(), Session{ID: testSessionID}); err == nil || got != (Resources{}) {
			t.Errorf("%s: reconciled %+v, %v", name, got, err)
		}
	}
	if _, err := newCloudflare().provisioner(t).Reconcile(t.Context(), Session{ID: "*"}); err == nil {
		t.Error("an invalid session ID was reconciled")
	}

	// Resources of other sessions are ignored.
	api := newCloudflare()
	api.replies["GET /dns_records"] = list(strings.ReplaceAll(dns, testHost, "other.openvaultdb.com") + "," + dns)
	api.replies["GET /workers/routes"] = list(strings.ReplaceAll(route, testHost, "other.openvaultdb.com") + "," + route)
	if got, err := api.provisioner(t).Reconcile(t.Context(), Session{ID: testSessionID}); err != nil || got != (Resources{TunnelID: "tunnel", DNSID: "dns", RouteID: "route"}) {
		t.Errorf("resources = %+v, %v", got, err)
	}
}

func TestCleanupContinuesAfterAFailure(t *testing.T) {
	api := newCloudflare()
	api.replies["DELETE /dns_records/dns"] = "!"
	api.replies["DELETE /connections"] = "!"
	err := api.provisioner(t).Delete(t.Context(), Session{Resources: Resources{DNSID: "dns", TunnelID: "tunnel", RouteID: "route"}})
	if err == nil || strings.Count(err.Error(), errTest.Error()) != 2 || len(api.requests) != 3 {
		t.Errorf("error = %v, requests = %v", err, api.requests)
	}
}

func TestUnusableResourceIDIsNotRequested(t *testing.T) {
	api := newCloudflare()
	if _, err := api.provisioner(t).Token(t.Context(), Session{Resources: Resources{TunnelID: "bad\nid"}}); err == nil || len(api.requests) != 0 {
		t.Errorf("error = %v, requests = %v", err, api.requests)
	}
}

func TestEdgeControlValidation(t *testing.T) {
	for name, args := range map[string][3]string{
		"no secret": {"https://worker.example", " ", "openvaultdb.com"},
		"no suffix": {"https://worker.example", "secret", "."},
		"a path":    {"https://worker.example", "secret", "openvaultdb.com/x"},
	} {
		if _, err := NewHTTPControl(args[0], args[1], args[2], nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	status := http.StatusOK
	var failure error
	requests := 0
	control, err := NewHTTPControl("https://worker.example", "secret", "openvaultdb.com", &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		requests++
		if failure != nil {
			return nil, failure
		}
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	valid := EdgeSession{
		OwnerUserID: "u1", SpaceID: "s1", DatabaseID: DatabaseID, ExpiresAt: time.Now().Add(time.Minute),
		OriginURL: "https://" + testHost + "/", OriginToken: "origin",
	}
	for name, edit := range map[string]func(id *string, session *EdgeSession){
		"short session ID":  func(id *string, _ *EdgeSession) { *id = "short" },
		"unsafe session ID": func(id *string, _ *EdgeSession) { *id = "session/0000000001" },
		"no owner":          func(_ *string, session *EdgeSession) { session.OwnerUserID = "" },
		"unsafe Space":      func(_ *string, session *EdgeSession) { session.SpaceID = "s/1" },
		"expired":           func(_ *string, session *EdgeSession) { session.ExpiresAt = time.Now() },
	} {
		id, session := testSessionID, valid
		edit(&id, &session)
		if err = control.Put(t.Context(), id, session); err == nil {
			t.Errorf("%s: published", name)
		}
	}
	if err = control.Delete(t.Context(), "short"); err == nil || requests != 0 {
		t.Errorf("delete = %v after %d requests", err, requests)
	}
	if err = control.Put(t.Context(), testSessionID, valid); err != nil {
		t.Error(err)
	}
	if status = http.StatusForbidden; control.Delete(t.Context(), testSessionID) == nil {
		t.Error("a refused deletion was reported as done")
	}
	failure = errTest
	if err = control.Delete(t.Context(), testSessionID); !errors.Is(err, errTest) {
		t.Errorf("delete = %v", err)
	}
}

func TestDefaultIDsAreRandom(t *testing.T) {
	first, err1 := RandomIDGenerator{}.NewSessionID()
	second, err2 := RandomIDGenerator{}.NewSessionID()
	if err1 != nil || err2 != nil || first == second || !safeSessionID(first) {
		t.Errorf("IDs = %q, %q, %v, %v", first, second, err1, err2)
	}
}

// contributor adds no Contactus records to a new Space.
type contributor struct{}

func (contributor) BuildSpaceCreationRecords(coretypes.SpaceID, string, briefs4contactus.ContactBrief, time.Time, string) ([]record.Record, error) {
	return nil, nil
}

func TestDemoSpaceIsCreatedOnce(t *testing.T) {
	db := sneatcoretesting.NewInMemoryTestDB()
	user := dbo4userus.NewUserEntry("u1")
	user.Data.Type, user.Data.Status, user.Data.Title = "person", dbmodels.StatusActive, "User"
	user.Data.Gender, user.Data.AgeGroup = "unknown", "unknown"
	user.Data.Created.Client.HostOrApp, user.Data.Created.Client.RemoteAddr = "test", "127.0.0.1"
	user.Data.CreatedAt, user.Data.CreatedBy = testNow, "u1"
	if err := db.RunReadwriteTransaction(t.Context(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, user.Record)
	}); err != nil {
		t.Fatal(err)
	}
	facade4spaceus.RegisterContactusSpaceContributor(contributor{})
	t.Cleanup(func() { facade4spaceus.RegisterContactusSpaceContributor(nil) })
	ctx := facade.WithSneatDB(t.Context(), db)
	first, err := (SpaceFacadeCreator{}).EnsureDemoSpace(ctx, "u1", "ovdb-demo-sneat-space")
	if err != nil || first == "" {
		t.Fatalf("Space = %q, %v", first, err)
	}
	if again, err := (SpaceFacadeCreator{}).EnsureDemoSpace(ctx, "u1", "ovdb-demo-sneat-space"); err != nil || again != first {
		t.Errorf("second request: Space %q, %v; want %q", again, err, first)
	}
}

// failingStore fails the named operations.
type failingStore struct {
	*memoryStore
	fail map[string]bool
}

func (s *failingStore) err(operation string) error {
	if s.fail[operation] {
		return errTest
	}
	return nil
}

func (s *failingStore) LoadPending(ctx context.Context, owner, id string) (Session, error) {
	if err := errors.Join(ctx.Err(), s.err("load")); err != nil {
		return Session{}, err
	}
	return s.memoryStore.LoadPending(ctx, owner, id)
}

func (s *failingStore) ResolveUncertain(ctx context.Context, owner, id string, resources Resources) error {
	if err := s.err("resolve"); err != nil {
		return err
	}
	return s.memoryStore.ResolveUncertain(ctx, owner, id, resources)
}

func (s *failingStore) Activate(ctx context.Context, owner, id string) (Session, *Session, error) {
	if err := s.err("activate"); err != nil {
		return Session{}, nil, err
	}
	return s.memoryStore.Activate(ctx, owner, id)
}

func (s *failingStore) Expired(ctx context.Context, now time.Time, limit int) ([]Session, error) {
	if err := s.err("expired"); err != nil {
		return nil, err
	}
	return s.memoryStore.Expired(ctx, now, limit)
}

func (s *failingStore) BeginExpiredCleanup(ctx context.Context, id string, now time.Time) (Session, error) {
	if err := s.err("expire"); err != nil {
		return Session{}, err
	}
	return s.memoryStore.BeginExpiredCleanup(ctx, id, now)
}

func (s *failingStore) CompleteReplacementCleanup(ctx context.Context, owner, operation, previous string) error {
	if err := s.err("replace"); err != nil {
		return err
	}
	return s.memoryStore.CompleteReplacementCleanup(ctx, owner, operation, previous)
}

func TestStoreFailures(t *testing.T) {
	setup := func(t *testing.T, fail ...string) (s *Service, store *failingStore, now *time.Time, tunnels *fakeTunnel) {
		t.Helper()
		store = &failingStore{memoryStore: newMemoryStore(), fail: map[string]bool{}}
		for _, operation := range fail {
			store.fail[operation] = true
		}
		start := testNow
		now, tunnels = &start, new(fakeTunnel)
		s, err := NewService(Config{Store: store, Spaces: &fakeSpaces{}, Tunnels: tunnels, Edge: &fakeEdge{}, IDs: &fakeIDs{}, Now: func() time.Time { return *now }, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return s, store, now, tunnels
	}
	create := func(s *Service, requestID string) (Session, error) {
		return s.Create(context.Background(), "user_1", requestID, 6832, "origin")
	}

	// Capacity stays reserved while it is unknown what exists.
	for operation, capacity := range map[string]int{"load": 1, "resolve": 1, "activate": 0} {
		s, store, _, _ := setup(t, operation)
		if _, err := create(s, "r1"); !errors.Is(err, errTest) || store.capacity != capacity {
			t.Errorf("%s: error = %v, capacity = %d", operation, err, store.capacity)
		}
	}

	for _, breakCleanup := range []func(*failingStore, *fakeTunnel){
		func(store *failingStore, _ *fakeTunnel) { store.fail["replace"] = true },
		func(_ *failingStore, tunnels *fakeTunnel) { tunnels.failDelete = true },
	} {
		s, store, now, tunnels := setup(t)
		if _, err := create(s, "r1"); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(OwnerAdmissionInterval)
		breakCleanup(store, tunnels)
		next, err := create(s, "r2")
		if err != nil || store.capacity != 2 || store.sessions[next.ID].CleanupError == "" {
			t.Errorf("replacement = %+v, %v, capacity %d", store.sessions[next.ID], err, store.capacity)
		}
	}

	s, _, _, _ := setup(t, "expired")
	if err := s.SweepExpired(t.Context()); !errors.Is(err, errTest) {
		t.Errorf("sweep = %v", err)
	}
	if _, err := s.Get(t.Context(), "user_1", "space_1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("get = %v", err)
	}

	for _, operation := range []string{"expire", "resolve", "delete", ""} {
		s, store, now, tunnels := setup(t)
		if operation == "resolve" {
			tunnels.failProvision = true
		}
		_, _ = create(s, "r1")
		*now = now.Add(MaxLifetime)
		store.fail[operation], tunnels.failDelete = true, operation == "delete"
		if err := s.SweepExpired(t.Context()); (err == nil) != (operation == "") || store.capacity == 0 != (operation == "") {
			t.Errorf("sweep with failing %q = %v, capacity %d", operation, err, store.capacity)
		}
	}

	// A session of a busy owner waits for the next sweep.
	s, store, now, _ := setup(t)
	if _, err := create(s, "r1"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(MaxLifetime)
	store.op["user_1"] = "another operation"
	if err := s.SweepExpired(t.Context()); err != nil || store.capacity != 1 {
		t.Errorf("sweep = %v, capacity %d", err, store.capacity)
	}
}

// edgeFunc is an edge that publishes with a function.
type edgeFunc struct {
	fakeEdge
	put func() error
}

func (e *edgeFunc) Put(context.Context, string, EdgeSession) error { return e.put() }

func TestReservationIsReleasedWhenTheCallerHasGone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	store := &failingStore{memoryStore: newMemoryStore(), fail: map[string]bool{}}
	edge := &edgeFunc{put: func() error { cancel(); return ctx.Err() }}
	s, err := NewService(Config{Store: store, Spaces: &fakeSpaces{}, Tunnels: new(fakeTunnel), Edge: edge, IDs: &fakeIDs{}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Create(ctx, "user_1", "r1", 6832, "origin"); !errors.Is(err, context.Canceled) || store.capacity != 0 {
		t.Errorf("create = %v, capacity %d", err, store.capacity)
	}
	edge.put = func() error { store.fail["load"] = true; return errTest }
	if _, err = s.Create(t.Context(), "user_2", "r2", 6832, "origin"); !errors.Is(err, errTest) || store.capacity != 1 {
		t.Errorf("create = %v, capacity %d", err, store.capacity)
	}
}

type badIDs struct{}

func (badIDs) NewSessionID() (string, error) { return "short", nil }

type tokenlessTunnel struct{ fakeTunnel }

func (*tokenlessTunnel) Token(context.Context, Session) (string, error) { return "", errTest }

func TestServiceDependencies(t *testing.T) {
	config := Config{Store: newMemoryStore(), Spaces: &fakeSpaces{}, Tunnels: new(tokenlessTunnel), Edge: &fakeEdge{}, IDs: &fakeIDs{}, Enabled: true}
	s, err := NewService(config)
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.Create(t.Context(), "user_1", "r1", 6832, "origin")
	if left := time.Until(session.ExpiresAt); err != nil || left <= 0 || left > MaxLifetime {
		t.Errorf("session = %+v, %v", session, err)
	}
	if _, err = s.Create(t.Context(), "user_1", "r1", 6832, "origin"); !errors.Is(err, errTest) {
		t.Errorf("replay without a token = %v", err)
	}
	config.IDs = badIDs{}
	if s, err = NewService(config); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Create(t.Context(), "user_1", "r2", 6832, "origin"); err == nil {
		t.Error("an unsafe session ID was used")
	}
	config.Store = nil
	if _, err = NewService(config); err == nil {
		t.Error("a service without a store was created")
	}
}
