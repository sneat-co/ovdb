package facade4ovdb

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/demo4ovdb"
)

func TestDemoFacadeNeverReturnsSessionOriginHostname(t *testing.T) {
	response := demoSessionFromLifecycle(demo4ovdb.Session{ID: "session-0000000001", OwnerUserID: "user_1", SpaceID: "space_1", ExpiresAt: time.Now().Add(time.Hour), TunnelToken: "connector-token"})
	if response.ProxyURL != "https://cloud.openvaultdb.com/users/user_1/demo-sneat-space/ovdb" || strings.Contains(response.ProxyURL, "ovdb-demo-") {
		t.Fatalf("proxy URL=%q", response.ProxyURL)
	}
}

type adapterSpaces struct{}

func (adapterSpaces) EnsureDemoSpace(context.Context, string, string) (string, error) {
	return "space_adapter", nil
}

type adapterIDs struct{}

func (adapterIDs) NewSessionID() (string, error) { return "session-00000000adapter", nil }

type adapterTunnels struct{}

func (adapterTunnels) Provision(_ context.Context, _ demo4ovdb.Session, _ string, persist func(demo4ovdb.Resources) error) (string, string, error) {
	if err := persist(demo4ovdb.Resources{RouteID: "route", TunnelID: "tunnel", DNSID: "dns"}); err != nil {
		return "", "", err
	}
	return "https://ovdb-demo-session-00000000adapter.openvaultdb.com/", "connector-token", nil
}
func (adapterTunnels) Token(context.Context, demo4ovdb.Session) (string, error) {
	return "connector-token", nil
}
func (adapterTunnels) Reconcile(context.Context, demo4ovdb.Session) (demo4ovdb.Resources, error) {
	return demo4ovdb.Resources{}, errors.New("not used")
}
func (adapterTunnels) Delete(context.Context, demo4ovdb.Session) error { return nil }

type adapterEdge struct{}

func (adapterEdge) Put(context.Context, string, demo4ovdb.EdgeSession) error { return nil }
func (adapterEdge) Delete(context.Context, string) error                     { return nil }

func TestDemoServiceAdapterUsesLifecycleForCreateGetAndEnd(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	if err := db.RunReadwriteTransaction(t.Context(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		capacity := map[string]int{"initializationVersion": 1, "reservations": 0}
		key := record.NewKeyWithParentAndID(record.NewKeyWithID("ext", "ovdb"), "demoSessionCapacity", "active")
		return tx.Set(ctx, record.NewRecordWithData(key, &capacity))
	}); err != nil {
		t.Fatal(err)
	}
	store, err := dal4ovdb.NewDemoSessionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle, err := demo4ovdb.NewService(demo4ovdb.Config{
		Store: store, Spaces: adapterSpaces{}, Tunnels: adapterTunnels{}, Edge: adapterEdge{}, IDs: adapterIDs{}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	adapter := NewDemoServiceAdapter(lifecycle)
	created, err := adapter.Create(context.Background(), "owner_adapter", DemoSessionRequest{RequestID: "request_adapter", App: "listus", LocalPort: 6832, OriginToken: "origin"})
	if err != nil || created.TunnelToken != "connector-token" || strings.Contains(created.ProxyURL, "ovdb-demo-") {
		t.Fatalf("created=%+v err=%v", created, err)
	}
	metadata, err := adapter.Get(context.Background(), "owner_adapter", "space_adapter")
	if err != nil || metadata.SessionID != created.SessionID || metadata.ProxyURL != created.ProxyURL {
		t.Fatalf("metadata=%+v err=%v", metadata, err)
	}
	if err = adapter.End(context.Background(), "owner_adapter", created.SessionID); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredDemoSessionsBindingCanBeEnabledAndCleared(t *testing.T) {
	original := demoSessions
	t.Cleanup(func() { ConfigureDemoSessions(original) })
	ConfigureDemoSessions(nil)
	if _, err := NewDemoSessions(context.Background()); err == nil {
		t.Fatal("cleared demo binding should remain disabled")
	}
	bound := &DemoServiceAdapter{}
	ConfigureDemoSessions(bound)
	if got, err := NewDemoSessions(context.Background()); err != nil || got != bound {
		t.Fatalf("bound demo service=%T err=%v", got, err)
	}
}
