package dal4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/demo4ovdb"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
	"github.com/sneat-co/ovdb/backend/internal/faultdb"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

var testNow = time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

// put stores data as it is: pass a type without Validate for a broken record.
func put(t *testing.T, db dal.DB, key *record.Key, data any) {
	t.Helper()
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, record.NewRecordWithData(key, data))
	}); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, db dal.DB, key *record.Key) {
	t.Helper()
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Delete(ctx, key)
	}); err != nil {
		t.Fatal(err)
	}
}

func mustDo(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, what string, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Errorf("%s: error = %v, want %v", what, got, want)
	}
}

// stores gives access to every store of one database.
type stores struct {
	db          dal.DB
	demo        *DemoSessionStore
	sandboxes   *SandboxStore
	devices     *DeviceAuthStore
	connections *ConnectionStore
	exports     *ExportStore
}

func storesOf(db dal.DB) stores {
	return stores{db, &DemoSessionStore{db: db}, &SandboxStore{db: db}, &DeviceAuthStore{db: db}, &ConnectionStore{db: db}, &ExportStore{db: db}}
}

func newStores(t *testing.T) stores {
	t.Helper()
	db := sneatcoretesting.NewInMemoryTestDB()
	put(t, db, globalKey(demoCapacityCollection, demoCapacityID), &demoCapacity{InitializationVersion: 1})
	put(t, db, CurrentStateKey(), &sandboxCapacityRecord{InitializationVersion: 1})
	return storesOf(db)
}

func newDemo(id string) demo4ovdb.Session {
	return demo4ovdb.Session{
		ID: id, OwnerUserID: "u1", SpaceID: "s1", RequestID: "request-" + id, OriginTokenHash: "hash-" + id,
		LocalPort: 6832, ExpiresAt: testNow.Add(demo4ovdb.MaxLifetime),
	}
}

func (s stores) beginDemo(t *testing.T, session demo4ovdb.Session) {
	t.Helper()
	_, err := s.demo.Begin(t.Context(), session, 10)
	mustDo(t, err)
}

func (s stores) activeDemo(t *testing.T) {
	t.Helper()
	s.beginDemo(t, newDemo("d1"))
	_, _, err := s.demo.Activate(t.Context(), "u1", "d1")
	mustDo(t, err)
}

// replacingDemo has d2 provisioned to replace the active d1.
func (s stores) replacingDemo(t *testing.T) {
	t.Helper()
	s.activeDemo(t)
	next := newDemo("d2")
	next.ExpiresAt = next.ExpiresAt.Add(demo4ovdb.OwnerAdmissionInterval)
	s.beginDemo(t, next)
}

func newSandbox(id string) sandbox4ovdb.Sandbox {
	return sandbox4ovdb.Sandbox{
		ID: id, OwnerUserID: "u1", DatasetID: "all", RequestID: "r1", BranchName: "branch-" + id,
		State: sandbox4ovdb.StatePending, CreatedAt: testNow, LastActivityAt: testNow,
	}
}

func (s stores) reserveSandbox(t *testing.T) {
	t.Helper()
	_, _, err := s.sandboxes.Reserve(t.Context(), newSandbox("b1"), 10)
	mustDo(t, err)
}

func (s stores) activeSandbox(t *testing.T) {
	t.Helper()
	s.reserveSandbox(t)
	mustDo(t, s.sandboxes.PersistBranchResources(t.Context(), "u1", "b1", "p", "b", "e", 0),
		s.sandboxes.ActivateBranch(t.Context(), "u1", "b1", map[string]int64{"chinook": 1}, 1, 2))
}

func newAuthorization() (*deviceauth4ovdb.Authorization, *deviceauth4ovdb.UserCodeRef) {
	authorization := &deviceauth4ovdb.Authorization{
		ClientID: deviceauth4ovdb.ClientIDOvdbCLI, Scopes: []string{deviceauth4ovdb.ScopeAccountRead},
		Status: deviceauth4ovdb.AuthorizationPending, CreatedAt: testNow, ExpiresAt: testNow.Add(time.Minute), PollIntervalSeconds: 5,
	}
	return authorization, &deviceauth4ovdb.UserCodeRef{AuthorizationID: "a1", ExpiresAt: authorization.ExpiresAt}
}

func newToken() *deviceauth4ovdb.AccessToken {
	return &deviceauth4ovdb.AccessToken{
		AuthorizationID: "a1", DeviceID: "dvc1", ClientID: deviceauth4ovdb.ClientIDOvdbCLI, UserID: "u1",
		Scopes: []string{deviceauth4ovdb.ScopeAccountRead}, CreatedAt: testNow, ExpiresAt: testNow.Add(time.Hour),
	}
}

func (s stores) approvedDevice(t *testing.T) {
	t.Helper()
	authorization, ref := newAuthorization()
	mustDo(t, s.devices.CreateAuthorization(t.Context(), "a1", "code1", authorization, ref),
		s.devices.DecideAuthorization(t.Context(), "code1", "u1", deviceauth4ovdb.DecisionApprove, testNow))
}

func (s stores) exchange(ctx context.Context, tokenID string) (deviceauth4ovdb.ExchangeResult, error) {
	return s.devices.ExchangeAuthorization(ctx, "a1", tokenID, deviceauth4ovdb.ClientIDOvdbCLI, newToken(), testNow)
}

func newConnection(spaceIDs ...string) *connection4ovdb.Connection {
	return &connection4ovdb.Connection{
		ID: "c1", ApplicationID: "app", CreatedByUserID: "u1", InstallationID: 1, RepositoryID: 2,
		Owner: "octo", Name: "vault", Branch: "main", SpaceIDs: spaceIDs,
		Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingPending},
	}
}

func (s stores) connect(t *testing.T) {
	t.Helper()
	_, _, err := s.connections.EnsureConnection(t.Context(), newConnection("s1"))
	mustDo(t, err)
}

func newSession() *connection4ovdb.Session {
	return &connection4ovdb.Session{
		ID: "n1", ApplicationID: "app", UserID: "u1", SpaceID: "s1", Operation: connection4ovdb.ConnectOperation,
		NonceHash: make([]byte, 32), CreatedAt: testNow, ExpiresAt: testNow.Add(time.Minute),
	}
}

// TestStorageFailuresReachTheCaller fails each storage operation of each store
// method in turn.
func TestStorageFailuresReachTheCaller(t *testing.T) {
	t.Parallel()
	nothing := func(stores, *testing.T) {}
	for name, tc := range map[string]struct {
		prepare func(s stores, t *testing.T)
		run     func(ctx context.Context, s stores) error
	}{
		"demo begin": {stores.activeDemo, func(ctx context.Context, s stores) error {
			next := newDemo("d2")
			next.ExpiresAt = next.ExpiresAt.Add(demo4ovdb.OwnerAdmissionInterval)
			_, err := s.demo.Begin(ctx, next, 10)
			return err
		}},
		"demo resources": {func(s stores, t *testing.T) { s.beginDemo(t, newDemo("d1")) }, func(ctx context.Context, s stores) error {
			return s.demo.PersistResources(ctx, "u1", "d1", demo4ovdb.Resources{TunnelID: "t"})
		}},
		"demo pending": {func(s stores, t *testing.T) { s.beginDemo(t, newDemo("d1")) }, func(ctx context.Context, s stores) error {
			_, err := s.demo.LoadPending(ctx, "u1", "d1")
			return err
		}},
		"demo activate": {stores.replacingDemo, func(ctx context.Context, s stores) error {
			_, _, err := s.demo.Activate(ctx, "u1", "d2")
			return err
		}},
		"demo active": {stores.activeDemo, func(ctx context.Context, s stores) error {
			_, err := s.demo.Active(ctx, "u1", "s1", testNow)
			return err
		}},
		"demo end": {stores.activeDemo, func(ctx context.Context, s stores) error {
			_, err := s.demo.BeginEnd(ctx, "u1", "d1")
			return err
		}},
		"demo expiry": {stores.activeDemo, func(ctx context.Context, s stores) error {
			_, err := s.demo.BeginExpiredCleanup(ctx, "d1", testNow.Add(demo4ovdb.MaxLifetime))
			return err
		}},
		"demo cleanup": {func(s stores, t *testing.T) { s.beginDemo(t, newDemo("d1")) }, func(ctx context.Context, s stores) error {
			return s.demo.CompleteCleanup(ctx, "u1", "d1")
		}},
		"demo replacement cleanup": {func(s stores, t *testing.T) {
			s.replacingDemo(t)
			_, _, err := s.demo.Activate(t.Context(), "u1", "d2")
			mustDo(t, err)
		}, func(ctx context.Context, s stores) error {
			return s.demo.CompleteReplacementCleanup(ctx, "u1", "d2", "d1")
		}},
		"demo cleanup failure": {func(s stores, t *testing.T) { s.beginDemo(t, newDemo("d1")) }, func(ctx context.Context, s stores) error {
			return s.demo.RecordCleanupFailure(ctx, "u1", "d1", errors.New("still there"))
		}},
		"expired demos": {nothing, func(ctx context.Context, s stores) error { _, err := s.demo.Expired(ctx, testNow, 1); return err }},

		"sandbox reserve": {nothing, func(ctx context.Context, s stores) error {
			_, _, err := s.sandboxes.Reserve(ctx, newSandbox("b1"), 1)
			return err
		}},
		"sandbox replay": {stores.reserveSandbox, func(ctx context.Context, s stores) error {
			_, _, err := s.sandboxes.Reserve(ctx, newSandbox("b2"), 1)
			return err
		}},
		"sandbox resources": {stores.reserveSandbox, func(ctx context.Context, s stores) error {
			return s.sandboxes.PersistBranchResources(ctx, "u1", "b1", "p", "b", "e", 0)
		}},
		"sandbox load": {stores.reserveSandbox, func(ctx context.Context, s stores) error { _, err := s.sandboxes.LoadOwner(ctx, "u1"); return err }},
		"sandbox touch": {stores.activeSandbox, func(ctx context.Context, s stores) error {
			return s.sandboxes.Touch(ctx, "b1", testNow)
		}},
		"sandbox query": {stores.activeSandbox, func(ctx context.Context, s stores) error {
			return s.sandboxes.BeginQuery(ctx, "u1", "b1", "l1", testNow, time.Minute)
		}},
		"sandbox query end": {func(s stores, t *testing.T) {
			s.activeSandbox(t)
			mustDo(t, s.sandboxes.BeginQuery(t.Context(), "u1", "b1", "l1", testNow, time.Minute))
		}, func(ctx context.Context, s stores) error { return s.sandboxes.EndQuery(ctx, "u1", "b1", "l1") }},
		"sandbox delete": {stores.activeSandbox, func(ctx context.Context, s stores) error {
			_, err := s.sandboxes.BeginDelete(ctx, "u1", "b1")
			return err
		}},
		"sandbox delete complete": {stores.activeSandbox, func(ctx context.Context, s stores) error { return s.sandboxes.CompleteDelete(ctx, "u1", "b1") }},
		"expired sandboxes": {nothing, func(ctx context.Context, s stores) error {
			_, err := s.sandboxes.Expired(ctx, testNow, testNow, 1)
			return err
		}},

		"device create": {nothing, func(ctx context.Context, s stores) error {
			authorization, ref := newAuthorization()
			return s.devices.CreateAuthorization(ctx, "a1", "code1", authorization, ref)
		}},
		"device preview": {stores.approvedDevice, func(ctx context.Context, s stores) error {
			_, err := s.devices.GetAuthorizationByUserCode(ctx, "code1")
			return err
		}},
		"device decision": {func(s stores, t *testing.T) {
			authorization, ref := newAuthorization()
			mustDo(t, s.devices.CreateAuthorization(t.Context(), "a1", "code1", authorization, ref))
		}, func(ctx context.Context, s stores) error {
			return s.devices.DecideAuthorization(ctx, "code1", "u1", deviceauth4ovdb.DecisionApprove, testNow)
		}},
		"device exchange": {stores.approvedDevice, func(ctx context.Context, s stores) error { _, err := s.exchange(ctx, "t1"); return err }},
		"token": {putToken, func(ctx context.Context, s stores) error {
			_, err := s.devices.GetAccessToken(ctx, "t1", testNow)
			return err
		}},
		"token by device": {putToken, func(ctx context.Context, s stores) error {
			_, err := s.devices.GetAccessTokenByDeviceID(ctx, "dvc1")
			return err
		}},
		"token revoke": {putToken, func(ctx context.Context, s stores) error { return s.devices.RevokeAccessToken(ctx, "t1", testNow) }},
		"token revoke by user": {putToken, func(ctx context.Context, s stores) error {
			return s.devices.RevokeAccessTokenForUser(ctx, "t1", "u1", testNow)
		}},
		"token touch": {putToken, func(ctx context.Context, s stores) error { return s.devices.TouchAccessToken(ctx, "t1", testNow) }},

		"connection": {stores.connect, func(ctx context.Context, s stores) error {
			_, err := s.connections.GetConnection(ctx, "c1")
			return err
		}},
		"for a Space": {stores.connect, func(ctx context.Context, s stores) error {
			_, err := s.connections.GetConnectionForSpace(ctx, "app", "s1")
			return err
		}},
		"connect": {stores.connect, func(ctx context.Context, s stores) error {
			_, _, err := s.connections.EnsureConnection(ctx, newConnection("s2"))
			return err
		}},
		"connection update": {stores.connect, func(ctx context.Context, s stores) error {
			_, err := s.connections.UpdateConnection(ctx, "c1", func(c *connection4ovdb.Connection) error { c.Name = "renamed"; return nil })
			return err
		}},
		"session create": {nothing, func(ctx context.Context, s stores) error { return s.connections.CreateSession(ctx, newSession()) }},

		"export": {putExport, func(ctx context.Context, s stores) error { _, err := s.exports.GetExport(ctx, "e1"); return err }},
		"export create": {nothing, func(ctx context.Context, s stores) error {
			return s.exports.CreateExport(ctx, &export4ovdb.Receipt{ID: "e1"})
		}},
		"export update": {putExport, func(ctx context.Context, s stores) error {
			_, err := s.exports.UpdateExport(ctx, "e1", func(*export4ovdb.Receipt) error { return nil })
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := faultdb.Sweep(func() (dal.DB, func(dal.DB) error) {
				s := newStores(t)
				tc.prepare(s, t)
				return s.db, func(db dal.DB) error { return tc.run(t.Context(), storesOf(db)) }
			}); err != nil {
				t.Error(err)
			}
		})
	}
}

func putToken(s stores, t *testing.T) { put(t, s.db, accessTokenKey("t1"), newToken()) }

func putExport(s stores, t *testing.T) {
	mustDo(t, s.exports.CreateExport(t.Context(), &export4ovdb.Receipt{ID: "e1"}))
}

func TestStorageFailuresWhenConsumingASession(t *testing.T) {
	t.Parallel()
	if err := faultdb.Sweep(func() (dal.DB, func(dal.DB) error) {
		// The nonce hash has no JSON form, so the in-memory database would lose it.
		s := storesOf(&connectionStoreFakeDB{values: map[string]any{}})
		mustDo(t, s.connections.CreateSession(t.Context(), newSession()))
		return s.db, func(db dal.DB) error {
			_, err := storesOf(db).connections.ConsumeSession(t.Context(), "n1", make([]byte, 32), "app", "u1", testNow)
			return err
		}
	}); err != nil {
		t.Error(err)
	}
}
