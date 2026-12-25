package dal4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/demo4ovdb"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
)

func TestDemoSessionRules(t *testing.T) {
	t.Parallel()
	if _, err := NewDemoSessionStore(nil); err == nil {
		t.Error("a store without a database was created")
	}
	resources := demo4ovdb.Resources{TunnelID: "t"}
	for name, tc := range map[string]struct {
		prepare func(s stores, t *testing.T)
		run     func(ctx context.Context, s *DemoSessionStore) error
		want    error
	}{
		"begin while another is provisioned": {beginD1, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.Begin(ctx, newDemo("d2"), 10)
			return err
		}, demo4ovdb.ErrBusy},
		"resources of an active session": {stores.activeDemo, func(ctx context.Context, s *DemoSessionStore) error {
			return s.PersistResources(ctx, "u1", "d1", resources)
		}, demo4ovdb.ErrBusy},
		"pending session that is active": {stores.activeDemo, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.LoadPending(ctx, "u1", "d1")
			return err
		}, demo4ovdb.ErrBusy},
		"unknown pending session": {beginD1, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.LoadPending(ctx, "u1", "d9")
			return err
		}, demo4ovdb.ErrNotFound},
		"activate twice": {stores.activeDemo, func(ctx context.Context, s *DemoSessionStore) error {
			_, _, err := s.Activate(ctx, "u1", "d1")
			return err
		}, demo4ovdb.ErrBusy},
		"active session of another Space": {stores.activeDemo, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.Active(ctx, "u1", "s2", testNow)
			return err
		}, demo4ovdb.ErrNotFound},
		"expired active session": {stores.activeDemo, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.Active(ctx, "u1", "s1", testNow.Add(demo4ovdb.MaxLifetime))
			return err
		}, demo4ovdb.ErrNotFound},
		"active session of a new user": {beginD1, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.Active(ctx, "u2", "s1", testNow)
			return err
		}, demo4ovdb.ErrNotFound},
		"active session before the first activation": {beginD1, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.Active(ctx, "u1", "s1", testNow)
			return err
		}, demo4ovdb.ErrNotFound},
		"end a pending session": {beginD1, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.BeginEnd(ctx, "u1", "d1")
			return err
		}, demo4ovdb.ErrNotFound},
		"end an unknown session": {beginD1, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.BeginEnd(ctx, "u1", "d9")
			return err
		}, demo4ovdb.ErrNotFound},
		"expire too early": {stores.activeDemo, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.BeginExpiredCleanup(ctx, "d1", testNow)
			return err
		}, demo4ovdb.ErrNotFound},
		"expire during a replacement": {stores.replacingDemo, func(ctx context.Context, s *DemoSessionStore) error {
			_, err := s.BeginExpiredCleanup(ctx, "d1", testNow.Add(demo4ovdb.MaxLifetime))
			return err
		}, demo4ovdb.ErrBusy},
		"uncertainty of an active session": {stores.activeDemo, func(ctx context.Context, s *DemoSessionStore) error {
			return s.MarkProvisionUncertain(ctx, "u1", "d1", errors.New("timeout"))
		}, demo4ovdb.ErrBusy},
		"resolve a certain session": {beginD1, func(ctx context.Context, s *DemoSessionStore) error {
			return s.ResolveUncertain(ctx, "u1", "d1", resources)
		}, demo4ovdb.ErrBusy},
		"clean up an active session": {stores.activeDemo, func(ctx context.Context, s *DemoSessionStore) error {
			return s.CompleteCleanup(ctx, "u1", "d1")
		}, demo4ovdb.ErrBusy},
		"clean up the replaced session too early": {stores.replacingDemo, func(ctx context.Context, s *DemoSessionStore) error {
			return s.CompleteReplacementCleanup(ctx, "u1", "d2", "d1")
		}, demo4ovdb.ErrBusy},
		"cleanup failure outside an operation": {stores.activeDemo, func(ctx context.Context, s *DemoSessionStore) error {
			return s.RecordCleanupFailure(ctx, "u1", "d1", errors.New("still there"))
		}, demo4ovdb.ErrBusy},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStores(t)
			tc.prepare(s, t)
			wantErr(t, name, tc.run(t.Context(), s.demo), tc.want)
		})
	}

	s := newStores(t)
	if _, err := s.demo.Begin(t.Context(), demo4ovdb.Session{}, 1); err == nil {
		t.Error("an empty reservation was accepted")
	}
	if err := s.demo.MarkProvisionUncertain(t.Context(), "u1", "d1", nil); err == nil {
		t.Error("uncertainty without a cause was accepted")
	}
	if err := s.demo.RecordCleanupFailure(t.Context(), "u1", "d1", nil); err != nil {
		t.Errorf("no failure to record: %v", err)
	}
	if _, err := s.demo.Expired(t.Context(), testNow, 0); err == nil {
		t.Error("an unlimited expiry query was accepted")
	}
}

func beginD1(s stores, t *testing.T) { s.beginDemo(t, newDemo("d1")) }

func TestEndedDemoSessionIsNotActive(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.activeDemo(t)
	_, err := s.demo.BeginEnd(t.Context(), "u1", "d1")
	mustDo(t, err, s.demo.CompleteCleanup(t.Context(), "u1", "d1"))
	active, err := s.demo.Active(t.Context(), "u1", "s1", testNow)
	if active != nil {
		t.Errorf("active = %+v", active)
	}
	wantErr(t, "active", err, demo4ovdb.ErrNotFound)
}

func TestDemoCapacityNeverBecomesNegative(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	beginD1(s, t)
	remove(t, s.db, globalKey(demoCapacityCollection, demoCapacityID))
	if err := s.demo.CompleteCleanup(t.Context(), "u1", "d1"); err == nil {
		t.Error("capacity was returned twice")
	}
}

func TestExpiredDemoSessionsAreLimitedInTotal(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.activeDemo(t)
	other := newDemo("d2")
	other.OwnerUserID = "u2"
	s.beginDemo(t, other)
	late := testNow.Add(demo4ovdb.MaxLifetime)
	for limit := 1; limit <= 2; limit++ {
		if items, err := s.demo.Expired(t.Context(), late, limit); err != nil || len(items) != limit {
			t.Errorf("limit %d: %+v, %v", limit, items, err)
		}
	}
}

// TestRetriedReservationForgetsTheEarlierAttempt ends the active session between
// two attempts of one reservation.
func TestRetriedReservationForgetsTheEarlierAttempt(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.activeDemo(t)
	next := newDemo("d2")
	next.ExpiresAt = next.ExpiresAt.Add(demo4ovdb.OwnerAdmissionInterval)
	db := conflictingDB{DB: s.db, between: func() {
		_, err := s.demo.BeginEnd(t.Context(), "u1", "d1")
		mustDo(t, err, s.demo.CompleteCleanup(t.Context(), "u1", "d1"))
	}}
	result, err := storesOf(db).demo.Begin(t.Context(), next, 10)
	if err != nil || result.Session.PreviousSessionID != "" {
		t.Errorf("reservation = %+v, %v; it replaces a session that has ended", result.Session, err)
	}
}

// conflictingDB rolls the first attempt of a transaction back and lets another
// writer change the data before the second one.
type conflictingDB struct {
	dal.DB
	between func()
}

var errConflict = errors.New("conflict")

func (db conflictingDB) RunReadwriteTransaction(ctx context.Context, worker dal.RWTxWorker, opts ...dal.TransactionOption) error {
	_ = db.DB.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		_ = worker(ctx, tx)
		return errConflict
	}, opts...)
	db.between()
	return db.DB.RunReadwriteTransaction(ctx, worker, opts...)
}

func TestSandboxRules(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prepare func(s stores, t *testing.T)
		run     func(ctx context.Context, s *SandboxStore) error
		want    error
	}{
		"over capacity": {stores.reserveSandbox, func(ctx context.Context, s *SandboxStore) error {
			other := newSandbox("b2")
			other.OwnerUserID = "u2"
			_, _, err := s.Reserve(ctx, other, 1)
			return err
		}, sandbox4ovdb.ErrSandboxBusy},
		"another branch": {stores.activeSandbox, func(ctx context.Context, s *SandboxStore) error {
			return s.PersistBranchResources(ctx, "u1", "b1", "p", "b2", "e", 0)
		}, sandbox4ovdb.ErrSandboxBusy},
		"touch before activation": {stores.reserveSandbox, func(ctx context.Context, s *SandboxStore) error {
			return s.Touch(ctx, "b1", testNow)
		}, sandbox4ovdb.ErrSandboxGone},
		"query before activation": {stores.reserveSandbox, func(ctx context.Context, s *SandboxStore) error {
			return s.BeginQuery(ctx, "u1", "b1", "l1", testNow, time.Minute)
		}, sandbox4ovdb.ErrSandboxGone},
		"second query": {leaseQuery, func(ctx context.Context, s *SandboxStore) error {
			return s.BeginQuery(ctx, "u1", "b1", "l2", testNow, time.Minute)
		}, sandbox4ovdb.ErrSandboxBusy},
		"query after an abandoned one": {leaseQuery, func(ctx context.Context, s *SandboxStore) error {
			return s.BeginQuery(ctx, "u1", "b1", "l2", testNow.Add(time.Minute), time.Minute)
		}, nil},
		"end another query": {leaseQuery, func(ctx context.Context, s *SandboxStore) error {
			return s.EndQuery(ctx, "u1", "b1", "l2")
		}, sandbox4ovdb.ErrSandboxBusy},
		"sandbox without an ID": {stores.reserveSandbox, func(ctx context.Context, s *SandboxStore) error {
			return s.Touch(ctx, "", testNow)
		}, sandbox4ovdb.ErrSandboxGone},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStores(t)
			tc.prepare(s, t)
			wantErr(t, name, tc.run(t.Context(), s.sandboxes), tc.want)
		})
	}

	s := newStores(t)
	s.reserveSandbox(t)
	put(t, s.db, globalKey(sandboxOwnersCollection, "u2"), &sandboxOwnerRecord{OwnerUserID: "u2", SandboxID: "b1"})
	wantErr(t, "delete someone else's sandbox", func() error { _, err := s.sandboxes.BeginDelete(t.Context(), "u2", "b1"); return err }(), sandbox4ovdb.ErrSandboxGone)
	wantErr(t, "load someone else's sandbox", func() error { _, err := s.sandboxes.LoadOwner(t.Context(), "u2"); return err }(), sandbox4ovdb.ErrSandboxGone)
	if err := s.sandboxes.BeginQuery(t.Context(), "u1", "b1", "", testNow, time.Minute); err == nil {
		t.Error("a query without a lease was accepted")
	}
	if err := s.sandboxes.ActivateBranch(t.Context(), "u1", "b1", map[string]int64{"chinook": 1}, 1, 2); err == nil {
		t.Error("a sandbox without a branch was activated")
	}
}

func leaseQuery(s stores, t *testing.T) {
	s.activeSandbox(t)
	mustDo(t, s.sandboxes.BeginQuery(t.Context(), "u1", "b1", "l1", testNow, time.Minute))
}

func TestSandboxDeletionCanBeRepeated(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.activeSandbox(t)
	for range 2 {
		if got, err := s.sandboxes.BeginDelete(t.Context(), "u1", "b1"); err != nil || got.State != sandbox4ovdb.StateDeleting {
			t.Errorf("delete = %+v, %v", got, err)
		}
	}
	capacity := func() int {
		data := new(sandboxCapacityRecord)
		mustDo(t, s.db.Get(t.Context(), record.NewRecordWithData(CurrentStateKey(), data)))
		return data.Reservations
	}
	for range 2 {
		mustDo(t, s.sandboxes.CompleteDelete(t.Context(), "u1", "b1"))
		if got := capacity(); got != 0 {
			t.Errorf("reservations = %d", got)
		}
	}
	remove(t, s.db, CurrentStateKey())
	mustDo(t, s.sandboxes.CompleteDelete(t.Context(), "u1", "b1"))
	if err := s.db.Get(t.Context(), record.NewRecordWithData(CurrentStateKey(), new(sandboxCapacityRecord))); !record.IsNotFound(err) {
		t.Errorf("deleting nothing created a capacity record: %v", err)
	}
}

func TestExpiredSandboxesAreLimited(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	for _, owner := range []string{"u1", "u2"} {
		sandbox := newSandbox("of-" + owner)
		sandbox.OwnerUserID = owner
		_, _, err := s.sandboxes.Reserve(t.Context(), sandbox, 10)
		mustDo(t, err)
	}
	late := testNow.Add(24 * time.Hour)
	if items, err := s.sandboxes.Expired(t.Context(), late, late, 1); err != nil || len(items) != 1 {
		t.Errorf("expired = %+v, %v", items, err)
	}
}

func TestDeviceAuthorizationRules(t *testing.T) {
	t.Parallel()
	create := func(edit func(a *deviceauth4ovdb.Authorization, ref *deviceauth4ovdb.UserCodeRef)) error {
		s := newStores(t)
		authorization, ref := newAuthorization()
		edit(authorization, ref)
		return s.devices.CreateAuthorization(t.Context(), "a1", "code1", authorization, ref)
	}
	for name, edit := range map[string]func(a *deviceauth4ovdb.Authorization, ref *deviceauth4ovdb.UserCodeRef){
		"unknown client":        func(a *deviceauth4ovdb.Authorization, _ *deviceauth4ovdb.UserCodeRef) { a.ClientID = "other" },
		"reference to nothing":  func(_ *deviceauth4ovdb.Authorization, ref *deviceauth4ovdb.UserCodeRef) { ref.AuthorizationID = "" },
		"reference to another":  func(_ *deviceauth4ovdb.Authorization, ref *deviceauth4ovdb.UserCodeRef) { ref.AuthorizationID = "a2" },
		"different expiry time": func(_ *deviceauth4ovdb.Authorization, ref *deviceauth4ovdb.UserCodeRef) { ref.ExpiresAt = testNow },
	} {
		if err := create(edit); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	s := newStores(t)
	s.approvedDevice(t)
	authorization, ref := newAuthorization()
	ref.AuthorizationID = "a2"
	wantErr(t, "user code in use", s.devices.CreateAuthorization(t.Context(), "a2", "code1", authorization, ref), deviceauth4ovdb.ErrLookupCollision)
	wantErr(t, "unknown user code", s.devices.DecideAuthorization(t.Context(), "code9", "u1", deviceauth4ovdb.DecisionApprove, testNow), deviceauth4ovdb.ErrAuthorizationNotFound)
	if result, err := s.devices.ExchangeAuthorization(t.Context(), "a1", "t1", "other", newToken(), testNow); err != nil || result.Outcome != deviceauth4ovdb.ExchangeInvalid {
		t.Errorf("another client = %+v, %v", result, err)
	}
	if _, err := s.devices.ExchangeAuthorization(t.Context(), "a1", "t1", deviceauth4ovdb.ClientIDOvdbCLI, nil, testNow); err == nil {
		t.Error("exchanged for no token")
	}
	invalid := newToken()
	invalid.CreatedAt = time.Time{}
	if _, err := s.devices.ExchangeAuthorization(t.Context(), "a1", "t1", deviceauth4ovdb.ClientIDOvdbCLI, invalid, testNow); err == nil {
		t.Error("issued an invalid token")
	}
	putToken(s, t)
	_, err := s.exchange(t.Context(), "t1")
	wantErr(t, "token ID in use", err, deviceauth4ovdb.ErrLookupCollision)

	issued, err := s.exchange(t.Context(), "t2")
	if err != nil || issued.Outcome != deviceauth4ovdb.ExchangeIssued {
		t.Fatalf("exchange = %+v, %v", issued, err)
	}
	stored, err := s.devices.GetAuthorizationByUserCode(t.Context(), "code1")
	if err != nil || stored.Status != deviceauth4ovdb.AuthorizationConsumed || !stored.DecidedAt.Equal(testNow) || !stored.ConsumedAt.Equal(testNow) {
		t.Errorf("consumed authorization = %+v, %v", stored, err)
	}

	remove(t, s.db, authorizationKey("a1"))
	wantErr(t, "decide on a deleted authorization", s.devices.DecideAuthorization(t.Context(), "code1", "u1", deviceauth4ovdb.DecisionApprove, testNow), deviceauth4ovdb.ErrAuthorizationNotFound)
}

func TestPollTimeIsReturned(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	authorization, ref := newAuthorization()
	mustDo(t, s.devices.CreateAuthorization(t.Context(), "a1", "code1", authorization, ref))
	_, err := s.exchange(t.Context(), "t1")
	mustDo(t, err)
	if got, err := s.devices.GetAuthorizationByUserCode(t.Context(), "code1"); err != nil || !got.LastPollAt.Equal(testNow) {
		t.Errorf("authorization = %+v, %v", got, err)
	}
}

// TestLosingExchangeGetsNoToken lets another request exchange the code between
// two attempts of the transaction.
func TestLosingExchangeGetsNoToken(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.approvedDevice(t)
	db := conflictingDB{DB: s.db, between: func() {
		_, err := s.exchange(t.Context(), "winner")
		mustDo(t, err)
	}}
	result, err := storesOf(db).exchange(t.Context(), "loser")
	if err != nil || result.Outcome != deviceauth4ovdb.ExchangeConsumed || result.Token != nil {
		t.Errorf("result = %+v, %v", result, err)
	}
}

type (
	rawAuthorization deviceauth4ovdb.Authorization
	rawUserCodeRef   deviceauth4ovdb.UserCodeRef
	rawAccessToken   deviceauth4ovdb.AccessToken
)

func TestInvalidStoredDeviceRecordsAreReported(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.approvedDevice(t)
	put(t, s.db, authorizationKey("a1"), &rawAuthorization{ClientID: deviceauth4ovdb.ClientIDOvdbCLI, Status: "lost", ExpiresAt: testNow.Add(time.Minute)})
	if _, err := s.devices.GetAuthorizationByUserCode(t.Context(), "code1"); err == nil {
		t.Error("an invalid authorization was returned")
	}
	if result, err := s.exchange(t.Context(), "t1"); err != nil || result.Outcome != deviceauth4ovdb.ExchangeInvalid {
		t.Errorf("exchange of an unknown status = %+v, %v", result, err)
	}
	put(t, s.db, userCodeKey("code1"), &rawUserCodeRef{})
	if _, err := s.devices.GetAuthorizationByUserCode(t.Context(), "code1"); err == nil {
		t.Error("an invalid user-code reference was followed")
	}
	put(t, s.db, accessTokenKey("t1"), &rawAccessToken{UserID: "u1", ExpiresAt: testNow.Add(time.Hour)})
	if _, err := s.devices.GetAccessToken(t.Context(), "t1", testNow); err == nil || errors.Is(err, deviceauth4ovdb.ErrInvalidToken) {
		t.Errorf("invalid stored token: %v", err)
	}
	if _, err := s.devices.ListAccessTokens(t.Context(), "u1", 5); err == nil {
		t.Error("an invalid token was listed")
	}
}

func TestAccessTokenRules(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	putToken(s, t)
	ctx, later := t.Context(), testNow.Add(time.Minute)

	mustDo(t, s.devices.TouchAccessToken(ctx, "t1", testNow))
	_, err := s.devices.GetAccessTokenByDeviceID(ctx, "")
	wantErr(t, "no device", err, deviceauth4ovdb.ErrAuthorizedDeviceNotFound)
	wantErr(t, "touch an unknown token", s.devices.TouchAccessToken(ctx, "t9", testNow), deviceauth4ovdb.ErrInvalidToken)
	wantErr(t, "revoke for nobody", s.devices.RevokeAccessTokenForUser(ctx, "t1", "", testNow), deviceauth4ovdb.ErrAuthorizedDeviceNotFound)
	wantErr(t, "revoke an unknown token", s.devices.RevokeAccessTokenForUser(ctx, "t9", "u1", testNow), deviceauth4ovdb.ErrAuthorizedDeviceNotFound)

	// Only the first revocation counts, whoever repeats it.
	mustDo(t, s.devices.RevokeAccessToken(ctx, "t1", testNow), s.devices.RevokeAccessToken(ctx, "t1", later), s.devices.RevokeAccessTokenForUser(ctx, "t1", "u1", later))
	wantErr(t, "touch a revoked token", s.devices.TouchAccessToken(ctx, "t1", testNow), deviceauth4ovdb.ErrInvalidToken)
	stored, err := s.devices.GetAccessTokenByDeviceID(ctx, "dvc1")
	if err != nil || stored.ID != "t1" || !stored.Token.RevokedAt.Equal(testNow) || !stored.Token.LastUsedAt.Equal(testNow) {
		t.Errorf("stored = %+v, %v", stored, err)
	}

	put(t, s.db, accessTokenKey("t2"), newToken())
	if _, err = s.devices.GetAccessTokenByDeviceID(ctx, "dvc1"); err == nil {
		t.Error("two tokens of one device: one was chosen")
	}
}

func TestInvalidConnectionReferencesAreReported(t *testing.T) {
	t.Parallel()
	refKey := globalKey(spaceConnectionsCollection, spaceConnectionRefID("app", "s1"))
	for name, breakIt := range map[string]func(s stores, t *testing.T){
		"reference to another Space": func(s stores, t *testing.T) {
			put(t, s.db, refKey, &spaceConnectionRef{ApplicationID: "app", SpaceID: "s2", ConnectionID: "c1"})
		},
		"connection of another Space": func(s stores, t *testing.T) {
			put(t, s.db, globalKey(connectionsCollection, "c1"), newConnection("s2"))
		},
	} {
		s := newStores(t)
		s.connect(t)
		breakIt(s, t)
		if _, err := s.connections.GetConnectionForSpace(t.Context(), "app", "s1"); err == nil || errors.Is(err, connection4ovdb.ErrConnectionNotFound) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	s := newStores(t)
	s.connect(t)
	remove(t, s.db, globalKey(connectionsCollection, "c1"))
	_, err := s.connections.GetConnectionForSpace(t.Context(), "app", "s1")
	wantErr(t, "deleted connection", err, connection4ovdb.ErrConnectionNotFound)
}

func TestInvalidConnectionUpdateIsNotStored(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	s.connect(t)
	if _, err := s.connections.UpdateConnection(t.Context(), "c1", func(c *connection4ovdb.Connection) error { c.Branch = ""; return nil }); err == nil {
		t.Error("a connection without a branch was accepted")
	}
	if got, err := s.connections.GetConnection(t.Context(), "c1"); err != nil || got.Branch != "main" {
		t.Errorf("connection = %+v, %v", got, err)
	}
}

func TestExportUpdateCanBeRefused(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	if err := s.exports.CreateExport(t.Context(), nil); err == nil {
		t.Error("no export was accepted")
	}
	putExport(s, t)
	refused := errors.New("refused")
	_, err := s.exports.UpdateExport(t.Context(), "e1", func(v *export4ovdb.Receipt) error { v.State = "broken"; return refused })
	wantErr(t, "update", err, refused)
	if got, err := s.exports.GetExport(t.Context(), "e1"); err != nil || got.State != "" {
		t.Errorf("export = %+v, %v", got, err)
	}
}

func TestGrantAndUserKeys(t *testing.T) {
	t.Parallel()
	grant := NewServerGrantEntry("s1")
	if grant.ID != const4ovdb.ServerGrantID || grant.FullID != "s1:server" || grant.Key.String() != "spaces/s1/ext/ovdb/grants/server" ||
		grant.Data == nil || grant.Record.Key() != grant.Key {
		t.Errorf("grant = %+v, key %v", grant, grant.Key)
	}
	if user := NewUserOvdbEntry("u1"); user.ID != "u1" || user.Key.String() != "users/u1/ext/ovdb" {
		t.Errorf("user = %+v, key %v", user, user.Key)
	}
}

func TestSpaceWorkers(t *testing.T) {
	t.Parallel()
	s := newStores(t)
	space := dbo4spaceus.NewSpaceEntry("s1")
	space.Data.Type, space.Data.Title, space.Data.Status = coretypes.SpaceTypeFamily, "Family", dbmodels.StatusActive
	space.Data.CreatedAt, space.Data.CreatedBy, space.Data.UserIDs = testNow, "u1", []string{"u1"}
	space.Data.IncreaseVersion(testNow, "u1")
	put(t, s.db, space.Key, space.Data)
	ctx := facade.WithSneatDB(t.Context(), s.db)
	request := dto4spaceus.SpaceRequest{SpaceID: "s1"}

	member := facade.NewContextWithUserID(ctx, "u1")
	readCalls, writeCalls := 0, 0
	read := func(_ context.Context, _ dal.ReadTransaction, params *OvdbSpaceWorkerParams) error {
		readCalls++
		return checkParams(params)
	}
	write := func(_ facade.ContextWithUser, _ dal.ReadwriteTransaction, params *OvdbSpaceWorkerParams) error {
		writeCalls++
		return checkParams(params)
	}
	mustDo(t, RunReadonlyOvdbSpaceWorker(ctx, member.User(), request, read), RunOvdbSpaceWorker(member, request, write))
	if readCalls != 1 || writeCalls != 1 {
		t.Errorf("calls = %d, %d", readCalls, writeCalls)
	}
	// Only the writing worker checks the membership; readers do it themselves.
	if err := RunOvdbSpaceWorker(facade.NewContextWithUserID(ctx, "stranger"), request, write); !errors.Is(err, facade.ErrUnauthorized) || writeCalls != 1 {
		t.Errorf("stranger: %d calls, %v", writeCalls, err)
	}
}

func checkParams(params *OvdbSpaceWorkerParams) error {
	if params.UserID() != "u1" || params.Space.ID != "s1" || params.SpaceModuleEntry.Data == nil {
		return errors.New("wrong worker parameters")
	}
	var _ *dbo4ovdb.OvdbSpaceDbo = params.SpaceModuleEntry.Data
	return nil
}
