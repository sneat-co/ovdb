package dal4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/demo4ovdb"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
)

func TestGlobalStoresUseApprovedOVDBNamespace(t *testing.T) {
	collections := map[string]string{
		connectionsCollection: "connections", sessionsCollection: "connectionSessions", spaceConnectionsCollection: "spaceConnections",
		exportsCollection: "spaceExports", deviceAuthorizationsCollection: "deviceAuthorizations", deviceUserCodesCollection: "deviceUserCodes", deviceAccessTokensCollection: "accessTokens",
		demoSessionsCollection: "demoSessions", demoOwnersCollection: "demoSessionOwners", demoCapacityCollection: "demoSessionCapacity",
		sandboxCollection: "writableSandboxes", sandboxOwnersCollection: "writableSandboxOwners", sandboxCapacityCollection: "state",
	}
	if len(collections) != 13 {
		t.Fatal("collection mapping collided")
	}
	if CurrentStateKey().String() != "ext/ovdb/state/current" || CurrentSettingsKey().String() != "ext/ovdb/settings/current" || sandboxCapacityID != "current" {
		t.Fatal("OVDB singleton paths changed")
	}
	for collection, want := range collections {
		if collection != want {
			t.Errorf("collection=%s want=%s", collection, want)
		}
		if got := globalKey(collection, "opaque-id").String(); got != "ext/ovdb/"+want+"/opaque-id" {
			t.Errorf("placement=%s", got)
		}
	}
	for _, key := range []*record.Key{authorizationKey("auth"), userCodeKey("code"), accessTokenKey("token")} {
		if key.Parent() == nil || key.Parent().String() != "ext/ovdb" {
			t.Fatalf("device key=%s", key)
		}
	}
}

type scopedQueryDB struct {
	dal.DB
	t           *testing.T
	collections map[string]int
}

func (db scopedQueryDB) ExecuteQueryToRecordsReader(ctx context.Context, q dal.Query) (dal.RecordsReader, error) {
	query := q.(dal.StructuredQuery)
	from := query.From().Base().(dal.CollectionRef)
	if from.Parent() == nil || from.Parent().String() != "ext/ovdb" {
		db.t.Fatalf("root query=%s", from.Path())
	}
	key := query.IntoRecord().Key()
	if key.Parent() == nil || key.Parent().String() != "ext/ovdb" || key.Collection() != from.Name() {
		db.t.Fatalf("query result lost scope: %v", key)
	}
	db.collections[from.Name()]++
	return db.DB.ExecuteQueryToRecordsReader(ctx, q)
}
func TestGlobalStoreQueriesAndResultEnvelopesStayScoped(t *testing.T) {
	db := scopedQueryDB{DB: dalgo2memory.New(dalgo2memory.FirestoreProfile()), t: t, collections: map[string]int{}}
	auth, _ := NewDeviceAuthStore(db)
	now := time.Now().UTC()
	if _, err := auth.ListAccessTokens(t.Context(), "owner", 10); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.GetAccessTokenByDeviceID(t.Context(), "device"); !errors.Is(err, deviceauth4ovdb.ErrAuthorizedDeviceNotFound) {
		t.Fatal(err)
	}
	sandbox, _ := NewSandboxStore(db)
	if _, err := sandbox.Expired(t.Context(), now, now, 10); err != nil {
		t.Fatal(err)
	}
	demo, _ := NewDemoSessionStore(db)
	if _, err := demo.Expired(t.Context(), now, 10); err != nil {
		t.Fatal(err)
	}
	for collection, want := range map[string]int{deviceAccessTokensCollection: 2, sandboxCollection: 1, demoSessionsCollection: 3} {
		if db.collections[collection] != want {
			t.Errorf("query %s calls=%d want=%d", collection, db.collections[collection], want)
		}
	}
}

func TestOldRootDataCannotAuthorizeOrResolveConnections(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	now := time.Now().UTC()
	token := &deviceauth4ovdb.AccessToken{AuthorizationID: "auth", DeviceID: "device", ClientID: deviceauth4ovdb.ClientIDOvdbCLI, UserID: "owner", Scopes: []string{deviceauth4ovdb.ScopeAccountRead}, CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)}
	if err := token.Validate(); err != nil {
		t.Fatal(err)
	}
	authorization := &deviceauth4ovdb.Authorization{ClientID: token.ClientID, Scopes: token.Scopes, UserID: token.UserID, Status: deviceauth4ovdb.AuthorizationApproved, CreatedAt: token.CreatedAt, ExpiresAt: token.ExpiresAt, PollIntervalSeconds: 5}
	conn := &connection4ovdb.Connection{ID: "old-connection", ApplicationID: "app", CreatedByUserID: "owner", InstallationID: 1, RepositoryID: 1, Owner: "owner", Name: "vault", Branch: "main", Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingPending}, SpaceIDs: []string{"space"}}
	exp := &export4ovdb.Receipt{ID: "old-export", State: export4ovdb.StateMerged}
	if err := db.RunReadwriteTransaction(t.Context(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		for _, r := range []record.Record{
			record.NewRecordWithData(record.NewKeyWithID("ovdbAccessTokens", "old-token"), token),
			record.NewRecordWithData(record.NewKeyWithID("ovdbDeviceAuthorizations", "old-auth"), authorization),
			record.NewRecordWithData(record.NewKeyWithID("ovdbDeviceUserCodes", "old-code"), &deviceauth4ovdb.UserCodeRef{AuthorizationID: "old-auth", ExpiresAt: token.ExpiresAt}),
			record.NewRecordWithData(record.NewKeyWithID("ovdbConnections", conn.ID), conn),
			record.NewRecordWithData(record.NewKeyWithID("ovdbSpaceConnections", spaceConnectionRefID("app", "space")), &spaceConnectionRef{ApplicationID: "app", SpaceID: "space", ConnectionID: conn.ID}),
			record.NewRecordWithData(record.NewKeyWithID("ovdbSpaceExports", exp.ID), exp),
		} {
			if err := tx.Set(ctx, r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	auth, _ := NewDeviceAuthStore(db)
	if _, err := auth.GetAuthorizationByUserCode(t.Context(), "old-code"); err == nil {
		t.Fatal("legacy authorization code resolved")
	}
	if exchanged, err := auth.ExchangeAuthorization(t.Context(), "old-auth", "recreated-token", token.ClientID, token, now); err != nil || exchanged.Outcome != deviceauth4ovdb.ExchangeInvalid {
		t.Fatalf("legacy approved authorization issued token: %+v %v", exchanged, err)
	}
	if _, err := auth.GetAccessToken(t.Context(), "old-token", now); !errors.Is(err, deviceauth4ovdb.ErrInvalidToken) {
		t.Fatalf("legacy token accepted: %v", err)
	}
	if values, err := auth.ListAccessTokens(t.Context(), "owner", 10); err != nil || len(values) != 0 {
		t.Fatalf("legacy list=%v err=%v", values, err)
	}
	connections, _ := NewConnectionStore(db)
	if _, err := connections.GetConnection(t.Context(), conn.ID); !errors.Is(err, connection4ovdb.ErrConnectionNotFound) {
		t.Fatalf("legacy connection read=%v", err)
	}
	if _, err := connections.GetConnectionForSpace(t.Context(), "app", "space"); !errors.Is(err, connection4ovdb.ErrConnectionNotFound) {
		t.Fatalf("legacy mapping read=%v", err)
	}
	exports, _ := NewExportStore(db)
	if _, err := exports.GetExport(t.Context(), exp.ID); !errors.Is(err, export4ovdb.ErrExportNotFound) {
		t.Fatalf("legacy export read=%v", err)
	}
	// A fresh token in the approved namespace remains usable without touching the
	// old token or inferring ownership from another namespace.
	if err := db.RunReadwriteTransaction(t.Context(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, record.NewRecordWithData(accessTokenKey("fresh-token"), token))
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := auth.GetAccessToken(t.Context(), "fresh-token", now); err != nil || got.UserID != "owner" {
		t.Fatalf("fresh token=%v err=%v", got, err)
	}
}

// Existing lifecycle scenarios start from explicitly reconciled test capacity.
// Production has no automatic bootstrap; missing metadata must fail closed.
func newInitializedSandboxStore(t *testing.T, db dal.DB) (*SandboxStore, error) {
	t.Helper()
	if db == nil {
		return NewSandboxStore(db)
	}
	if err := db.RunReadwriteTransaction(t.Context(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, record.NewRecordWithData(globalKey(sandboxCapacityCollection, sandboxCapacityID), &sandboxCapacityRecord{InitializationVersion: 1}))
	}); err != nil {
		t.Fatal(err)
	}
	return NewSandboxStore(db)
}
func newInitializedDemoSessionStore(t *testing.T, db dal.DB) (*DemoSessionStore, error) {
	t.Helper()
	if strict, ok := db.(*readBeforeWriteDB); ok {
		strict.values[globalKey(demoCapacityCollection, demoCapacityID).String()] = &demoCapacity{InitializationVersion: 1}
	} else {
		if err := db.RunReadwriteTransaction(t.Context(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return tx.Set(ctx, record.NewRecordWithData(globalKey(demoCapacityCollection, demoCapacityID), &demoCapacity{InitializationVersion: 1}))
		}); err != nil {
			t.Fatal(err)
		}
	}
	return NewDemoSessionStore(db)
}

func TestCapacityNamespaceRequiresExplicitInitialization(t *testing.T) {
	for _, state := range []string{"missing", "uninitialized", "negative"} {
		t.Run(state, func(t *testing.T) {
			db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
			if state != "missing" {
				version, count := 0, 0
				if state == "negative" {
					version, count = 1, -1
				}
				if err := db.RunReadwriteTransaction(t.Context(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
					if err := tx.Set(ctx, record.NewRecordWithData(globalKey(demoCapacityCollection, demoCapacityID), &demoCapacity{InitializationVersion: version, Reservations: count})); err != nil {
						return err
					}
					return tx.Set(ctx, record.NewRecordWithData(globalKey(sandboxCapacityCollection, sandboxCapacityID), &sandboxCapacityRecord{InitializationVersion: version, Reservations: count}))
				}); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			demo, _ := NewDemoSessionStore(db)
			if _, err := demo.Begin(t.Context(), demo4ovdb.Session{ID: "session-new", OwnerUserID: "owner", SpaceID: "space", RequestID: "request", OriginTokenHash: "hash", LocalPort: 6832, ExpiresAt: now.Add(time.Hour)}, 100); !errors.Is(err, ErrCapacityUninitialized) {
				t.Fatalf("demo admission=%v", err)
			}
			sandbox, _ := NewSandboxStore(db)
			if _, _, err := sandbox.Reserve(t.Context(), sandbox4ovdb.Sandbox{ID: "sandbox-new", OwnerUserID: "owner", RequestID: "request", BranchName: "demodb-user-new"}, 100); !errors.Is(err, ErrCapacityUninitialized) {
				t.Fatalf("sandbox admission=%v", err)
			}
			for _, key := range []*record.Key{globalKey(demoOwnersCollection, "owner"), globalKey(sandboxOwnersCollection, "owner")} {
				r := record.NewRecordWithData(key, &map[string]any{})
				if err := db.Get(t.Context(), r); !record.IsNotFound(err) {
					t.Fatalf("failed admission wrote owner state: %s %v", key, err)
				}
			}
		})
	}
}
