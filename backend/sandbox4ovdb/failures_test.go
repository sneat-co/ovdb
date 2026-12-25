package sandbox4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

var errTest = errors.New("unavailable")

func noWait(context.Context, time.Duration) error { return nil }

// lifecycleStore fails the steps for which it has an error.
type lifecycleStore struct {
	createTestStore
	loadErr, beginDeleteErr, completeErr error
	failures                             []error
	sizes                                []int64
}

func (s *lifecycleStore) LoadOwner(context.Context, string) (Sandbox, error) {
	return s.sandbox, s.loadErr
}

func (s *lifecycleStore) BeginDelete(ctx context.Context, ownerID, id string) (Sandbox, error) {
	if s.beginDeleteErr != nil {
		return Sandbox{}, s.beginDeleteErr
	}
	return s.createTestStore.BeginDelete(ctx, ownerID, id)
}

func (s *lifecycleStore) CompleteDelete(ctx context.Context, ownerID, id string) error {
	if s.completeErr != nil {
		return s.completeErr
	}
	return s.createTestStore.CompleteDelete(ctx, ownerID, id)
}

func (s *lifecycleStore) RecordCleanupFailure(_ context.Context, _, _ string, err error) error {
	s.failures = append(s.failures, err)
	return nil
}

func (s *lifecycleStore) PersistBranchResources(ctx context.Context, ownerID, id, projectID, branchID, endpointID string, size int64) error {
	s.sizes = append(s.sizes, size)
	return s.createTestStore.PersistBranchResources(ctx, ownerID, id, projectID, branchID, endpointID, size)
}

func (s *lifecycleStore) Expired(context.Context, time.Time, time.Time, int) ([]Sandbox, error) {
	return s.expired, s.loadErr
}

type failingIDs struct{}

func (failingIDs) NewID() (string, error) { return "", errTest }

// lifecycleFixture has a service with one active sandbox and its branch.
func lifecycleFixture() (*BranchService, *lifecycleStore, *createTestProvider) {
	store, provider := new(lifecycleStore), new(createTestProvider)
	service := testBranchService(&store.createTestStore, provider, createTestBootstrap{})
	service.store, service.wait = store, noWait
	store.sandbox = Sandbox{ID: "lease-1", OwnerUserID: "user-1", State: StateActive, ProjectID: "project-1", BranchID: "br-child", BranchName: "demodb-user-lease-1", CreatedAt: time.Now()}
	provider.branch = NeonBranch{ID: "br-child", ProjectID: "project-1", Name: "demodb-user-lease-1", State: "ready"}
	return service, store, provider
}

func TestCreateFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*BranchService, *lifecycleStore, *createTestProvider)
		want string
	}{
		"ID": {func(s *BranchService, _ *lifecycleStore, _ *createTestProvider) { s.ids = failingIDs{} }, errTest.Error()},
		"activity of a replay": {func(_ *BranchService, s *lifecycleStore, _ *createTestProvider) {
			s.existing, s.touchErr = Sandbox{ID: "x", State: StateActive}, errTest
		}, errTest.Error()},
		"resources of a found branch": {func(_ *BranchService, _ *lifecycleStore, p *createTestProvider) {
			p.found, p.resourcesErr = true, errTest
		}, errTest.Error()},
		"measured size": {func(_ *BranchService, s *lifecycleStore, p *createTestProvider) {
			p.found, p.branch.LogicalSize, s.failPersistAfter = true, 4096, 1
		}, "persist failed"},
		"cleanup": {func(s *BranchService, store *lifecycleStore, _ *createTestProvider) {
			s.bootstrap, store.beginDeleteErr = createTestBootstrap{err: errTest}, errTest
		}, "cleanup remains pending"},
		"growth limit": {func(s *BranchService, _ *lifecycleStore, _ *createTestProvider) {
			s.bootstrap = createTestBootstrap{size: math.MaxInt64 / 10}
		}, "threshold overflow"},
	} {
		service, store, provider := lifecycleFixture()
		tc.edit(service, store, provider)
		if got, err := service.Create(t.Context(), "user-1", "", "request-1"); err == nil || !strings.Contains(err.Error(), tc.want) || store.activated {
			t.Errorf("%s: created %+v, %v", name, got, err)
		}
	}
}

func TestCreateContinuesWithAFoundBranch(t *testing.T) {
	service, store, provider := lifecycleFixture()
	provider.found, provider.branch.LogicalSize = true, 4096
	if _, err := service.Create(t.Context(), "user-1", "", "request-1"); err != nil {
		t.Fatal(err)
	}
	if provider.created != 0 || !store.activated || !reflect.DeepEqual(store.sizes, []int64{0, 4096}) {
		t.Errorf("created %d branches, activated: %v, sizes: %v", provider.created, store.activated, store.sizes)
	}
}

func TestFailedCreateRecordsAFailedCleanup(t *testing.T) {
	service, store, provider := lifecycleFixture()
	provider.getErr = errTest
	if err := service.cleanupFailedCreate("user-1", store.sandbox); err == nil || len(store.failures) != 1 || store.completed {
		t.Errorf("cleanup = %v, recorded %v", err, store.failures)
	}
}

func TestWaitReadyPolls(t *testing.T) {
	service, _, provider := lifecycleFixture()
	provider.branch.State = "init"
	waits := 0
	service.wait = func(_ context.Context, d time.Duration) error {
		if waits++; waits == 2 {
			provider.branch.State = "ready"
		}
		if d != pollInterval {
			t.Errorf("waited %v", d)
		}
		return nil
	}
	if got, err := service.waitReady(t.Context(), "br-child"); err != nil || got.ID != "br-child" || waits != 2 {
		t.Errorf("branch %+v, %v after %d waits", got, err, waits)
	}
	provider.branch.State = "init"
	service.wait = func(context.Context, time.Duration) error { return context.Canceled }
	if _, err := service.waitReady(t.Context(), "br-child"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled wait: %v", err)
	}
}

func TestGetExecuteAndDeleteFailures(t *testing.T) {
	type edit = func(*BranchService, *lifecycleStore, *createTestProvider)
	get := func(s *BranchService) error { _, err := s.Get(t.Context(), "user-1"); return err }
	execute := func(s *BranchService) error {
		_, err := s.Execute(t.Context(), "user-1", "chinook", "SELECT 1", nil)
		return err
	}
	remove := func(s *BranchService) error { return s.Delete(t.Context(), "user-1") }
	sweep := func(s *BranchService) error { return s.SweepExpired(t.Context(), 5) }
	load := func(_ *BranchService, s *lifecycleStore, _ *createTestProvider) { s.loadErr = errTest }
	for name, tc := range map[string]struct {
		call func(*BranchService) error
		edit edit
		want string
	}{
		"get":          {get, load, errTest.Error()},
		"get inactive": {get, func(_ *BranchService, s *lifecycleStore, _ *createTestProvider) { s.sandbox.State = StatePending }, ErrSandboxGone.Error()},
		"get branch":   {get, func(_ *BranchService, _ *lifecycleStore, p *createTestProvider) { p.getErr = errTest }, "refresh private Neon branch size"},
		"get size": {get, func(_ *BranchService, s *lifecycleStore, p *createTestProvider) {
			p.branch.LogicalSize, s.persistErr = 1, errTest
		}, errTest.Error()},
		"execute":       {execute, load, errTest.Error()},
		"execute lease": {execute, func(s *BranchService, _ *lifecycleStore, _ *createTestProvider) { s.ids = failingIDs{} }, errTest.Error()},
		"delete":        {remove, load, errTest.Error()},
		"delete begin":  {remove, func(_ *BranchService, s *lifecycleStore, _ *createTestProvider) { s.beginDeleteErr = errTest }, errTest.Error()},
		"delete another branch": {remove, func(_ *BranchService, _ *lifecycleStore, p *createTestProvider) {
			p.branch.Name = "production"
		}, "does not match"},
		"delete a foreign branch": {remove, func(_ *BranchService, s *lifecycleStore, p *createTestProvider) {
			s.sandbox.BranchID, p.found, p.branch.ProjectID = "", true, "project-2"
		}, "not owned"},
		"sweep": {sweep, load, errTest.Error()},
		"sweep complete": {sweep, func(_ *BranchService, s *lifecycleStore, _ *createTestProvider) {
			s.expired, s.completeErr = []Sandbox{s.sandbox}, errTest
		}, errTest.Error()},
	} {
		service, store, provider := lifecycleFixture()
		tc.edit(service, store, provider)
		if err := tc.call(service); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if strings.HasPrefix(name, "delete") && (provider.deleted != "" || store.completed) {
			t.Errorf("%s: deleted %q, completed: %v", name, provider.deleted, store.completed)
		}
	}
}

func TestDeleteOfAnAbsentBranchCompletes(t *testing.T) {
	service, store, provider := lifecycleFixture()
	provider.branch = NeonBranch{}
	if err := service.Delete(t.Context(), "user-1"); err != nil || !store.completed || provider.deleted != "" {
		t.Errorf("delete = %v, completed: %v", err, store.completed)
	}
}

func TestSweepGoesOnAfterAFailure(t *testing.T) {
	service, store, provider := lifecycleFixture()
	store.expired = []Sandbox{store.sandbox, store.sandbox}
	provider.getErr = errTest
	if err := service.SweepExpired(t.Context(), 5); err != nil || len(store.failures) != 2 || store.completed {
		t.Errorf("sweep = %v, recorded %v", err, store.failures)
	}
	store.beginDeleteErr = errTest
	if err := service.SweepExpired(t.Context(), 5); err != nil || len(store.failures) != 2 {
		t.Errorf("sweep of what cannot be deleted = %v, recorded %v", err, store.failures)
	}
}

func TestSmallRules(t *testing.T) {
	if _, err := growthLimit(0, 10); err == nil {
		t.Error("a growth limit of nothing")
	}
	service, _, _ := lifecycleFixture()
	if got := service.String(); got != "BranchService{project:project-1}" {
		t.Errorf("service = %s", got)
	}
	a, _ := randomIDGenerator{}.NewID()
	b, _ := randomIDGenerator{}.NewID()
	if a == b || len(a) != 32 || !safeOwnerID.MatchString(a) {
		t.Errorf("IDs %q and %q", a, b)
	}
	client, err := NewNeonClient(NeonConfig{APIKey: "secret"})
	if err != nil || client.baseURL.String() != defaultNeonAPI || strings.Contains(fmt.Sprintf("%v %#v", client, client), "secret") {
		t.Errorf("client = %v, %v", client, err)
	}
	if err = wait(t.Context(), time.Nanosecond); err != nil {
		t.Error(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = wait(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("wait = %v", err)
	}
}

// neonReplies has the replies of "METHOD path", below the project and given in
// turn, the last one ever after: a status and a body. Other requests fail.
type neonReplies map[string][]string

const (
	operationID  = "d8ac46eb-a757-42b1-9907-f78322ee394e"
	getChild     = "GET /branches/br-child"
	getEndpoints = "GET /branches/br-child/endpoints"
	child        = `200 {"branch":{"id":"br-child","project_id":"project-1","current_state":"ready"}}`
	endpoint     = `{"id":"ep-1","host":"ep-1.eu.aws.neon.tech","type":"read_write"}`
	endpoints    = `200 {"endpoints":[{"id":"ep-0","type":"read_only"},` + endpoint + `]}`
	uri          = `200 {"uri":"postgres://reader:pw@ep-1.eu.aws.neon.tech/chinook?sslmode=require"}`
	operations   = `,"operations":[{"id":"` + operationID + `","status":"running"}]}`
	notFound     = "404 {}"
)

func (n neonReplies) client(t *testing.T) *NeonClient {
	t.Helper()
	client, err := NewNeonClient(NeonConfig{APIKey: "key", HTTPClient: &http.Client{Transport: neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v2/projects/project-1")
		replies := n[key]
		if len(replies) == 0 {
			return nil, errTest
		}
		if len(replies) > 1 {
			n[key] = replies[1:]
		}
		var status int
		status, body := 0, replies[0]
		if _, err := fmt.Sscanf(body, "%d", &status); err != nil {
			t.Fatal(err)
		}
		return neonResponse(r, status, body[4:]), nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	client.wait = noWait
	return client
}

func TestNeonFailures(t *testing.T) {
	reveal := func(c *NeonClient) error {
		_, err := c.RevealRolePassword(t.Context(), "project-1", "br-child", "reader")
		return err
	}
	reset := func(c *NeonClient) error {
		return c.ResetRolePassword(t.Context(), "project-1", "br-child", "reader")
	}
	create := func(c *NeonClient) error {
		_, err := c.CreateChildBranch(t.Context(), "project-1", "br-source", "x", DefaultMinComputeUnits, DefaultMaxComputeUnits)
		return err
	}
	find := func(c *NeonClient) error {
		_, _, err := c.FindBranchByName(t.Context(), "project-1", "x")
		return err
	}
	connect := func(c *NeonClient) error {
		_, err := c.ConnectionInfo(t.Context(), "project-1", "br-child", "chinook", "reader")
		return err
	}
	remove := func(c *NeonClient) error { return c.DeleteBranch(t.Context(), "project-1", "br-child") }
	const postBranch, resetPath = "POST /branches", "POST /branches/br-child/roles/reader/reset_password"
	const getURI, deletePath = "GET /connection_uri", "DELETE /branches/br-child"
	const created = `201 {"branch":{"id":"br-child","project_id":"project-1"},"endpoints":[` + endpoint + `]`
	connection := func(uri string) neonReplies {
		return neonReplies{getChild: {child}, getEndpoints: {endpoints}, getURI: {uri}}
	}
	for name, tc := range map[string]struct {
		call    func(*NeonClient) error
		replies neonReplies
		want    string
	}{
		"network":                       {reveal, nil, "neon API request failed (GET)"},
		"no password":                   {reveal, neonReplies{"GET /branches/br-child/roles/reader/reveal_password": {"200 {}"}}, "did not return"},
		"no JSON":                       {reveal, neonReplies{"GET /branches/br-child/roles/reader/reveal_password": {"200 <html>"}}, "decode"},
		"reset":                         {reset, neonReplies{resetPath: {`500 {"code":"BROKEN"}`}}, "HTTP 500 for POST (BROKEN)"},
		"reset with an unsafe code":     {reset, neonReplies{resetPath: {`500 {"code":"a secret"}`}}, "HTTP 500 for POST"},
		"reset of a protected role":     {reset, neonReplies{resetPath: {`422 {"code":"ROLE_PROTECTED"}`}}, ErrNeonProtectedRole.Error()},
		"create without an endpoint":    {create, neonReplies{postBranch: {`201 {"branch":{"id":"br-child","project_id":"project-1"}}`}}, "omitted required resources"},
		"create and invalid operation":  {create, neonReplies{postBranch: {created + `,"operations":[{"id":"x"}]}`}}, "invalid operation ID"},
		"create and unknown operation":  {create, neonReplies{postBranch: {created + operations}}, "neon API request failed (GET)"},
		"find":                          {find, nil, "neon API request failed (GET)"},
		"branch of a connection":        {connect, nil, "load verified Neon branch endpoint"},
		"another branch":                {connect, neonReplies{getChild: {`200 {"branch":{"id":"br-other","project_id":"project-1"}}`}}, "load verified"},
		"endpoints":                     {connect, neonReplies{getChild: {child}}, "load verified"},
		"two endpoints":                 {connect, neonReplies{getChild: {child}, getEndpoints: {`200 {"endpoints":[` + endpoint + "," + endpoint + `]}`}}, "load verified"},
		"no endpoint":                   {connect, neonReplies{getChild: {child}, getEndpoints: {"200 {}"}}, "load verified"},
		"foreign endpoint":              {connect, neonReplies{getChild: {child}, getEndpoints: {`200 {"endpoints":[{"id":"ep-1","host":"ep-1.example.com","type":"read_write"}]}`}}, "load verified"},
		"connection":                    {connect, neonReplies{getChild: {child}, getEndpoints: {endpoints}}, "neon API request failed (GET)"},
		"connection without URI":        {connect, connection("200 {}"), "URI was not returned"},
		"connection to another host":    {connect, connection(strings.Replace(uri, "ep-1", "ep-2", 1)), "incomplete branch credentials"},
		"connection of another role":    {connect, connection(strings.Replace(uri, "reader", "owner", 1)), "mismatched database role"},
		"connection without a password": {connect, connection(strings.Replace(uri, ":pw", "", 1)), "mismatched database role"},
		"delete":                        {remove, nil, "neon API request failed (DELETE)"},
		"delete unconfirmed":            {remove, neonReplies{deletePath: {"200 {}"}}, "neon API request failed (GET)"},
	} {
		if err := tc.call(tc.replies.client(t)); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := connect(connection(uri).client(t)); err != nil {
		t.Errorf("the fixture is not valid: %v", err)
	}
	if err := (neonReplies{}).client(t).do(t.Context(), http.MethodPost, "/", nil, func() {}, http.StatusOK, nil); err == nil || !strings.Contains(err.Error(), "build Neon request") {
		t.Errorf("a body without a JSON form: %v", err)
	}
}

func TestNeonWaits(t *testing.T) {
	const deletePath, operationPath = "DELETE /branches/br-child", "GET /operations/" + operationID
	remove := func(c *NeonClient) error { return c.DeleteBranch(t.Context(), "project-1", "br-child") }
	deleting := func() neonReplies {
		return neonReplies{
			deletePath:    {"423 {}", "423 {}", "200 {" + strings.TrimPrefix(operations, ",")},
			operationPath: {`200 {"operation":{"status":"running"}}`, `200 {"operation":{"status":"finished"}}`},
			getChild:      {child, notFound},
		}
	}
	waits := 0
	client := deleting().client(t)
	client.wait = func(context.Context, time.Duration) error { waits++; return nil }
	if err := remove(client); err != nil || waits != 5 {
		t.Errorf("delete = %v after %d waits", err, waits)
	}
	for stop, want := range map[int]string{1: "operation lock", 3: "operation did not finish", 5: "branch deletion timed out"} {
		waits = 0
		client = deleting().client(t)
		client.wait = func(context.Context, time.Duration) error {
			if waits++; waits == stop {
				return context.Canceled
			}
			return nil
		}
		if err := remove(client); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("cancelled in wait %d: %v", stop, err)
		}
	}
	for name, replies := range map[string]neonReplies{
		"HTTP 423":      {deletePath: {"423 {}"}},
		"not confirmed": {deletePath: {"200 {}"}, getChild: {child}},
	} {
		client = replies.client(t)
		now := time.Unix(0, 0)
		client.now = func() time.Time { now = now.Add(10 * time.Second); return now }
		if err := remove(client); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("deletion that never ends: %v, want %s", err, name)
		}
	}
}

func TestNeonRejectsInvalidNames(t *testing.T) {
	client := neonReplies{}.client(t)
	ctx := t.Context()
	_, errReveal := client.RevealRolePassword(ctx, "project-1", "br-child", "bad role")
	_, errGet := client.GetBranch(ctx, "project-1", "BR")
	_, errCreate := client.CreateChildBranch(ctx, "project-1", "br-child", "x", 1, 1)
	_, _, errFind := client.FindBranchByName(ctx, "project-1", " x")
	_, errConnect := client.ConnectionInfo(ctx, "project-1", "br-child", "a;b", "reader")
	for name, err := range map[string]error{
		"reveal": errReveal, "get": errGet, "create": errCreate, "find": errFind, "connect": errConnect,
		"reset":  client.ResetRolePassword(ctx, "project-1", "", "reader"),
		"delete": client.DeleteBranch(ctx, strings.Repeat("a", 61), "br-child"),
	} {
		if err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if validNeonEndpointHost("ep-1", "ep-1..aws.neon.tech") || validOperationID(strings.Repeat("0", 36)) {
		t.Error("an invalid host or operation ID is valid")
	}
}

type closeFailure struct{ *bootstrapConn }

func (closeFailure) Close(context.Context) error { return errTest }

// TestBootstrapFailsAtEveryStep refuses the connections and the statements of a
// bootstrap in turn: none of them can be left out.
func TestBootstrapFailsAtEveryStep(t *testing.T) {
	connections := 0
	prepare := func(fail int, closing bool) error {
		p, resources, conn, _ := bootstrapFixture(t)
		connections = 0
		p.connectForTest = func(context.Context, string) (postgresConn, error) {
			if connections++; connections == fail && !closing {
				return nil, errTest
			} else if connections == fail {
				return closeFailure{conn}, nil
			}
			return conn, nil
		}
		_, err := p.PrepareWriter(t.Context(), resources, WriterRoleName, SampleDatabaseIDs)
		return err
	}
	if err := prepare(0, false); err != nil {
		t.Fatal(err)
	}
	for fail := range connections {
		if err := prepare(fail+1, false); err == nil {
			t.Errorf("prepared without connection %d", fail+1)
		}
	}
	for _, fail := range []int{1, 2, 3} { // whose session has changed a role
		if err := prepare(fail, true); err == nil {
			t.Errorf("prepared although connection %d was not closed", fail)
		}
	}
	for name, edit := range map[string]func(*BranchPostgres, *NeonBranchResources, *bootstrapConn){
		"unknown marker":  func(_ *BranchPostgres, _ *NeonBranchResources, c *bootstrapConn) { c.rowFailure = "shobj_description" },
		"complete marker": func(_ *BranchPostgres, _ *NeonBranchResources, c *bootstrapConn) { c.execFailure = "reset-v1:complete" },
		"role names": func(_ *BranchPostgres, _ *NeonBranchResources, c *bootstrapConn) {
			c.rowsFailureQuery, c.rowsScanErr = "pg_roles", errTest
		},
		"memberships": func(_ *BranchPostgres, _ *NeonBranchResources, c *bootstrapConn) {
			c.rowFailure = "FROM pg_auth_members m"
		},
		"attributes": func(_ *BranchPostgres, _ *NeonBranchResources, c *bootstrapConn) { c.rowFailure = "SELECT r.rolsuper" },
		"revoke login": func(_ *BranchPostgres, _ *NeonBranchResources, c *bootstrapConn) {
			c.execFailure = `FROM "demo_reader"`
		},
		"logins of a database": func(_ *BranchPostgres, _ *NeonBranchResources, c *bootstrapConn) {
			c.marker, c.queryFailure = inheritedRoleResetComplete, "pg_roles"
		},
		"provider without rotation": func(p *BranchPostgres, _ *NeonBranchResources, _ *bootstrapConn) { p.Provider = new(executeProvider) },
	} {
		p, resources, conn, _ := bootstrapFixture(t)
		edit(&p, &resources, conn)
		if _, err := p.PrepareWriter(t.Context(), resources, WriterRoleName, SampleDatabaseIDs); err == nil {
			t.Errorf("%s: prepared", name)
		}
	}
	p, resources, _, _ := bootstrapFixture(t)
	other := append([]string{"production"}, SampleDatabaseIDs[1:]...)
	if _, err := p.PrepareWriter(t.Context(), resources, WriterRoleName, other); err == nil {
		t.Error("prepared another database")
	}
	p.WriterPasswordKey = nil
	if err := p.ensureWriterRole(t.Context(), "project-1", "br-child", WriterRoleName); err == nil {
		t.Error("a writer without a password")
	}
}

func TestQueryIsRefused(t *testing.T) {
	p, sandbox, _, _ := executeFixture(t)
	if _, err := p.Execute(t.Context(), sandbox, "production", "SELECT 1", nil); err == nil {
		t.Error("a query of another database")
	}
	if _, err := p.Execute(t.Context(), sandbox, "chinook", " ", nil); err == nil {
		t.Error("an empty query")
	}
	p.WriterPasswordKey = nil
	if _, err := p.Execute(t.Context(), sandbox, "chinook", "SELECT 1", nil); err == nil {
		t.Error("a query without a writer password")
	}
	for _, plan := range []string{"{}", "[{}]"} {
		if got, err := classifyExplainPlan([]byte(plan)); err == nil {
			t.Errorf("plan %s = %s", plan, got)
		}
	}
	if got, err := classifyExplainPlan([]byte(`[{"Plan":{"Operation":"Update"}}]`)); err != nil || got != sandboxUpdate {
		t.Errorf("update = %s, %v", got, err)
	}
}

func TestSizeIsMeasuredAgainAfterAWrite(t *testing.T) {
	p, sandbox, _, conn := executeFixture(t)
	conn.plan = []byte(`[{"Plan":{"Operation":"Insert"}}]`)
	conn.tx.rows.command = "INSERT 0 1"
	connections, connect := 0, p.connectForTest
	p.connectForTest = func(ctx context.Context, dsn string) (postgresConn, error) {
		if connections++; connections == 3 {
			return nil, errTest
		}
		return connect(ctx, dsn)
	}
	if _, err := p.Execute(t.Context(), sandbox, "chinook", "INSERT", nil); err == nil || connections != 3 || conn.tx.committed {
		t.Errorf("insert = %v, committed: %v", err, conn.tx.committed)
	}
}

func TestByteLimitCountsTheWholeResult(t *testing.T) {
	p, sandbox, _, conn := executeFixture(t)
	query := func() (QueryResponse, error) {
		conn.tx.rows.values, conn.tx.rows.index = [][]any{{"<a>"}, {"b"}, {nil}}, 0
		return p.Execute(t.Context(), sandbox, "chinook", "SELECT 1", nil)
	}
	got, err := query()
	if err != nil {
		t.Fatal(err)
	}
	got.Command = "" // is not known while the rows are read
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if p.MaxBytes = len(encoded); p.MaxBytes == 0 {
		t.Fatal("nothing encoded")
	}
	if _, err = query(); err != nil {
		t.Errorf("a result of exactly the limit: %v", err)
	}
	p.MaxBytes--
	if _, err = query(); err == nil {
		t.Error("a result over the limit was returned")
	}
}

type marshaler struct{ json string }

func (m marshaler) MarshalJSON() ([]byte, error) { return []byte(m.json), nil }

func TestValuesAreEncoded(t *testing.T) {
	day := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	uuid := [16]byte{1, 2, 15: 3}
	for _, tc := range []struct {
		value any
		oid   uint32
		want  string
	}{
		{nil, 25, `null`},
		{"x", 25, `"x"`},
		{true, 16, `true`},
		{pgtype.Numeric{}, 1700, `null`},
		{marshaler{`{"a": 1}`}, 1, `{"a":1}`},
		{[]any{"x", int64(1), nil}, 1009, `["x","1",null]`},
		{[]any{day}, 1182, `["2026-01-02"]`},
		{[]any{day}, 1115, `["2026-01-02T03:04:05"]`},
		{[]any{day}, 1185, `["2026-01-02T03:04:05Z"]`},
		{[]any{uuid}, 2951, `["01020000-0000-0000-0000-000000000003"]`},
	} {
		value, err := safeJSONValue(tc.value, tc.oid)
		if err != nil {
			t.Errorf("%v: %v", tc.value, err)
			continue
		}
		if got, err := json.Marshal(value); err != nil || string(got) != tc.want {
			t.Errorf("%v = %s, %v; want %s", tc.value, got, err, tc.want)
		}
	}
	for _, value := range []any{marshaler{"{"}, []any{make(chan int)}, map[string]any{"a": make(chan int)}} {
		if got, err := safeJSONValue(value, 1); err == nil {
			t.Errorf("%T = %v", value, got)
		}
	}
	for _, raw := range []string{"\x02{}", ""} {
		if got, err := decodeExactJSON([]byte(raw), 3802, 1); err == nil {
			t.Errorf("JSONB %q = %s", raw, got)
		}
	}
	if got, err := decodeExactJSON([]byte("{} x"), 114, 0); err == nil {
		t.Errorf("JSON with a rest = %s", got)
	}
}

type passwordlessProvider struct {
	executeProvider
	password  string
	revealErr error
}

func (p *passwordlessProvider) ConnectionInfo(ctx context.Context, project, branch, database, role string) (NeonConnection, error) {
	info, err := p.executeProvider.ConnectionInfo(ctx, project, branch, database, role)
	info.Password = ""
	return info, err
}

func (p *passwordlessProvider) RevealRolePassword(context.Context, string, string, string) (string, error) {
	return p.password, p.revealErr
}

func TestPasswordIsRevealedWhenItIsMissing(t *testing.T) {
	provider := &passwordlessProvider{password: "pw"}
	p := BranchPostgres{Provider: provider, AdminRole: "owner"}
	if got, err := p.connection(t.Context(), "project-1", "br-child", "chinook", "owner"); err != nil || got.Password != "pw" {
		t.Errorf("connection = %v, %v", got, err)
	}
	provider.revealErr = errTest
	if _, err := p.connection(t.Context(), "project-1", "br-child", "chinook", "owner"); err == nil {
		t.Error("a connection without a password")
	}
}

func TestConnectUsesPostgreSQL(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // no connection is attempted
	var connectErr *pgconn.ConnectError
	if _, err := (BranchPostgres{}).connect(ctx, NeonConnection{Endpoint: "127.0.0.1", Database: "x", Role: "r"}, time.Second); !errors.As(err, &connectErr) || !errors.Is(err, context.Canceled) {
		t.Errorf("connect = %v", err)
	}
}
