package facade4ovdb

import (
	"context"
	"testing"
	"time"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/demo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/facade4spaceus"
	"github.com/sneat-co/sneat-core-modules/userus/dbo4userus"
	"github.com/sneat-co/sneat-ext-contracts/contactus/contactusmodels/briefs4contactus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
	"github.com/strongo/strongoapp/person"
	"github.com/strongo/strongoapp/with"
)

func validDemoServiceConfig() DemoServiceConfig {
	return DemoServiceConfig{
		CloudflareAccountID: "account", CloudflareZoneID: "zone", CloudflareAPIToken: "server-secret",
		WorkerScript: demoWorkerScript, OriginSuffix: demoOriginSuffix, WorkerURL: demoWorkerURL, ControlSecret: "control-secret",
	}
}

func TestNewConfiguredDemoSessionsUsesBackendOwnedComposition(t *testing.T) {
	ctx := facade.WithSneatDB(context.Background(), dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	service, err := NewConfiguredDemoSessions(ctx, validDemoServiceConfig())
	if err != nil {
		t.Fatal(err)
	}
	if service == nil {
		t.Fatal("factory returned nil demo service")
	}
	if err = service.SweepExpired(ctx); err != nil {
		t.Fatalf("empty expiry sweep=%v", err)
	}
}

func TestNewConfiguredDemoSessionsRejectsMutableEdgeTargets(t *testing.T) {
	for name, change := range map[string]func(*DemoServiceConfig){
		"worker URL":    func(c *DemoServiceConfig) { c.WorkerURL = "https://other.example" },
		"origin suffix": func(c *DemoServiceConfig) { c.OriginSuffix = "other.example" },
		"worker script": func(c *DemoServiceConfig) { c.WorkerScript = "other-worker" },
	} {
		t.Run(name, func(t *testing.T) {
			config := validDemoServiceConfig()
			change(&config)
			if _, err := NewConfiguredDemoSessions(context.Background(), config); err == nil {
				t.Fatal("factory accepted mutable edge target")
			}
		})
	}
}

type demoNoopContactusContributor struct{}

func (demoNoopContactusContributor) BuildSpaceCreationRecords(coretypes.SpaceID, string, briefs4contactus.ContactBrief, time.Time, string) ([]record.Record, error) {
	return nil, nil
}

func TestRegisteredDemoSpaceCreatorPersistsStableCatalogueRegistration(t *testing.T) {
	const userID = adminUserID
	db := sneatcoretesting.NewMemoryDB()
	user := dbo4userus.NewUserEntryWithDbo(userID, &dbo4userus.UserDbo{
		ContactBase: briefs4contactus.ContactBase{ContactBrief: briefs4contactus.ContactBrief{
			Type: briefs4contactus.ContactTypePerson, Gender: dbmodels.GenderUnknown, AgeGroup: dbmodels.AgeGroupAdult,
			Names: &person.NameFields{FirstName: "Demo"},
		}, Status: dbmodels.StatusActive},
		Created: dbmodels.CreatedInfo{Client: dbmodels.RemoteClientInfo{HostOrApp: "unit-test", RemoteAddr: "127.0.0.1"}},
	})
	user.Data.CountryID = with.UnknownCountryID
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Insert(ctx, user.Record)
	}); err != nil {
		t.Fatal(err)
	}
	facade4spaceus.RegisterContactusSpaceContributor(demoNoopContactusContributor{})
	t.Cleanup(func() { facade4spaceus.RegisterContactusSpaceContributor(nil) })
	mockSpaceMembershipResolver(t)
	ctx := facade.NewContextWithUserID(facade.WithSneatDB(context.Background(), db), userID)
	creator := registeredDemoSpaceCreator{}
	spaceID, err := creator.EnsureDemoSpace(ctx, userID, "ovdb-demo-sneat-space")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := creator.EnsureDemoSpace(ctx, userID, "ovdb-demo-sneat-space"); err != nil || again != spaceID {
		t.Fatalf("idempotent demo Space=%q err=%v", again, err)
	}
	grant := dal4ovdb.NewServerGrantEntry(coretypes.SpaceID(spaceID))
	if err = db.Get(ctx, grant.Record); err != nil {
		t.Fatal(err)
	}
	if grant.Data.HostURL != demo4ovdb.StableProxyURL(userID) || grant.Data.DatabaseID != demo4ovdb.DatabaseID || grant.Data.Status != dbo4ovdb.GrantStatusActive {
		t.Fatalf("catalogue registration=%+v", grant.Data)
	}
}
