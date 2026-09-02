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
	cloud "github.com/openvaultdb/openvaultdb-go/cloud"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-core-modules/userus/dbo4userus"
	"github.com/sneat-co/sneat-ext-contracts/contactus/contactusmodels/briefs4contactus"
	"github.com/sneat-co/sneat-ext-contracts/contactus/contactusmodels/const4contactus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
	"github.com/strongo/strongoapp/person"
	"github.com/strongo/strongoapp/with"
)

func TestDatabaseCatalogueListGetAndCurrentMembership(t *testing.T) {
	ctx, db, catalogue, userID, spaceID := seededDatabaseCatalogue(t)
	first, err := catalogue.List(ctx, userID, DatabaseCatalogueListRequest{PageSize: 1})
	if err != nil || len(first.Databases) != 1 || first.NextPageToken == "" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	all := map[string]cloud.Database{first.Databases[0].ID: first.Databases[0]}
	for first.NextPageToken != "" {
		first, err = catalogue.List(ctx, userID, DatabaseCatalogueListRequest{PageSize: 1, PageToken: first.NextPageToken})
		if err != nil || len(first.Databases) != 1 {
			t.Fatalf("continued page = %+v, %v", first, err)
		}
		all[first.Databases[0].ID] = first.Databases[0]
	}
	if len(all) != 3 {
		t.Fatalf("registrations = %+v", all)
	}
	paths := map[string]string{}
	for id, database := range all {
		if database.ID != id || database.SpaceID != string(spaceID) || database.Provider == "" {
			t.Fatalf("unsafe database projection: %+v", database)
		}
		if database.Provider == "github" {
			paths[database.Path] = database.ID
		}
		if _, err := catalogue.Get(ctx, userID, id); err != nil {
			t.Fatalf("get %q: %v", id, err)
		}
	}
	legacyPath, currentPath := legacyGrantManagedPath(spaceID), catalogueManagedPath(spaceID)
	if paths[legacyPath] == "" || paths[currentPath] == "" || paths[legacyPath] == paths[currentPath] {
		t.Fatalf("legacy/current GitHub paths must remain distinct: %+v", paths)
	}

	// Explicit Space selection is current-root authorized and works even when
	// the profile is no longer available as an enumeration aid.
	user := dbo4userus.NewUserEntry(userID)
	if err := db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Delete(ctx, user.Record.Key())
	}); err != nil {
		t.Fatal(err)
	}
	explicit, err := catalogue.List(ctx, userID, DatabaseCatalogueListRequest{Space: string(spaceID)})
	if err != nil || len(explicit.Databases) != 3 {
		t.Fatalf("explicit Space with no profile = %+v, %v", explicit, err)
	}
	space := dbo4spaceus.NewSpaceEntry(spaceID)
	if err := db.Get(ctx, space.Record); err != nil {
		t.Fatal(err)
	}
	space.Data.UserIDs = []string{"removed"}
	if err := setCatalogueTestRecord(ctx, db, space.Record); err != nil {
		t.Fatal(err)
	}
	if _, err := catalogue.Get(ctx, userID, explicit.Databases[0].ID); !errors.Is(err, ErrDatabaseCatalogueNotFound) {
		t.Fatalf("removed member get = %v", err)
	}
}

func TestDatabaseCatalogueHelpersRejectUnsafeInputs(t *testing.T) {
	spaceID := coretypes.SpaceID("helper_space")
	id := stableCatalogueID("github", string(spaceID), "octo/vault", "main", catalogueManagedPath(spaceID))
	parsedSpace, ok := catalogueIDSpace(id)
	if !ok || parsedSpace != spaceID || !isSafeOpaqueDatabaseID(id) {
		t.Fatalf("catalogue ID round trip = %q, %q, %t", id, parsedSpace, ok)
	}
	if _, ok := catalogueIDSpace("db1003bad"); ok || isSafeOpaqueDatabaseID("db1 invalid") {
		t.Fatal("invalid catalogue IDs accepted")
	}
	token := cataloguePageToken("personal", string(spaceID), id)
	cursor, err := parseCatalogueCursor(token, "personal")
	if err != nil || cursor.SpaceID != string(spaceID) || cursor.DatabaseID != id {
		t.Fatalf("cursor = %+v, %v", cursor, err)
	}
	if _, err := parseCatalogueCursor(token, "other"); !errors.Is(err, ErrDatabaseCatalogueInvalidRequest) {
		t.Fatalf("cross-filter cursor = %v", err)
	}
	for _, value := range []string{"octo/vault", "Octo/Vault"} {
		if canonicalGitHubRepository(value) != "octo/vault" {
			t.Fatalf("canonical repository = %q", value)
		}
	}
	if isSafeServerRegistration(&dbo4ovdb.ServerGrantDbo{HostURL: "https://user:password@vault.example/?token=x", DatabaseID: "db", Status: dbo4ovdb.GrantStatusActive}) {
		t.Fatal("credential-bearing server URL accepted")
	}
	if isSafeGitHubGrant(&dbo4ovdb.GitHubGrantDbo{Repo: "octo/vault", Branch: "main", Status: "unknown"}) {
		t.Fatal("unknown GitHub grant status accepted")
	}
	if githubConnectionStatus(connection4ovdb.OnboardingReady) != dbo4ovdb.GrantStatusActive || githubConnectionStatus("unexpected") != "onboarding" {
		t.Fatal("connection statuses are not truthful")
	}
}

func TestDatabaseCatalogueMissingProfileAndInvalidRequest(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	ctx := facade.WithSneatDB(context.Background(), db)
	catalogue, err := NewDatabaseCatalogue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	response, err := catalogue.List(ctx, "device_only", DatabaseCatalogueListRequest{})
	if err != nil || len(response.Databases) != 0 {
		t.Fatalf("profile-less list = %+v, %v", response, err)
	}
	if _, err := catalogue.List(ctx, "device_only", DatabaseCatalogueListRequest{Space: "not-valid!"}); !errors.Is(err, ErrDatabaseCatalogueInvalidRequest) {
		t.Fatalf("invalid Space selector = %v", err)
	}
	if _, err := catalogue.List(ctx, "device_only", DatabaseCatalogueListRequest{Space: "personal"}); !errors.Is(err, ErrDatabaseCatalogueNotFound) {
		t.Fatalf("missing personal Space = %v", err)
	}
}

func seededDatabaseCatalogue(t *testing.T) (context.Context, dal.DB, DatabaseCatalogue, string, coretypes.SpaceID) {
	t.Helper()
	const userID = "facade-catalogue-user"
	spaceID := coretypes.SpaceID("facadepersonal")
	now := time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC)
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	ctx := facade.WithSneatDB(context.Background(), db)
	user := dbo4userus.NewUserEntry(userID)
	user.Data.ContactBase = briefs4contactus.ContactBase{ContactBrief: briefs4contactus.ContactBrief{Type: briefs4contactus.ContactTypePerson, Gender: "unknown", AgeGroup: "unknown", Names: &person.NameFields{FirstName: "Facade", LastName: "User"}}, Status: dbmodels.StatusActive}
	user.Data.CreatedAt, user.Data.CreatedBy, user.Data.UpdatedAt, user.Data.UpdatedBy, user.Data.Version = now, userID, now, userID, 1
	user.Data.CountryID = with.UnknownCountryID
	user.Data.Created.Client.HostOrApp, user.Data.Created.Client.RemoteAddr = "test", "127.0.0.1"
	user.Data.SpaceIDs = []string{string(spaceID)}
	user.Data.Spaces = map[string]*dbo4userus.UserSpaceBrief{string(spaceID): {SpaceBrief: dbo4spaceus.SpaceBrief{Type: coretypes.SpaceTypePersonal, Status: dbmodels.StatusActive}, UserContactID: "contact-1", Roles: []string{const4contactus.SpaceMemberRoleOwner}}}
	if err := setCatalogueTestRecord(ctx, db, user.Record); err != nil {
		t.Fatal(err)
	}
	space := dbo4spaceus.NewSpaceEntry(spaceID)
	space.Data.Type, space.Data.Status, space.Data.UserIDs = coretypes.SpaceTypePersonal, dbmodels.StatusActive, []string{userID}
	space.Data.CreatedAt, space.Data.CreatedBy, space.Data.UpdatedAt, space.Data.UpdatedBy, space.Data.Version = now, userID, now, userID, 1
	if err := setCatalogueTestRecord(ctx, db, space.Record); err != nil {
		t.Fatal(err)
	}
	server := dal4ovdb.NewServerGrantEntry(spaceID)
	server.Data.HostURL, server.Data.DatabaseID, server.Data.Status = "https://vault.example", "personal", dbo4ovdb.GrantStatusActive
	server.Data.CreatedAt, server.Data.CreatedBy, server.Data.UpdatedAt, server.Data.UpdatedBy = now, userID, now, userID
	if err := setCatalogueTestRecord(ctx, db, server.Record); err != nil {
		t.Fatal(err)
	}
	store, err := dal4ovdb.NewConnectionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.EnsureConnection(ctx, &connection4ovdb.Connection{ID: "facade-connection", ApplicationID: SneatAppApplicationID, CreatedByUserID: userID, InstallationID: 1, RepositoryID: 1, Owner: "octo", Name: "vault", Branch: "main", SpaceIDs: []string{string(spaceID)}, Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingReady, ProfilePreexisting: true, DefaultHeadSHA: "head", CheckedHeadSHA: "head", CheckConclusion: connection4ovdb.CheckSuccess}, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	grant := dal4ovdb.NewGitHubGrantEntry(spaceID)
	grant.Data.InstallationID, grant.Data.Repo, grant.Data.Branch, grant.Data.Status = 1, "Octo/Vault", "main", dbo4ovdb.GitHubGrantStatusActive
	grant.Data.CreatedAt, grant.Data.CreatedBy = now, userID
	if err := setCatalogueTestRecord(ctx, db, grant.Record); err != nil {
		t.Fatal(err)
	}
	catalogue, err := NewDatabaseCatalogue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, db, catalogue, userID, spaceID
}

func setCatalogueTestRecord(ctx context.Context, db dal.DB, value record.Record) error {
	return db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, value)
	})
}

func TestCataloguePathDedupeIncludesManagedPath(t *testing.T) {
	entries := []cloud.Database{{Provider: "github", SpaceID: "space", Repository: "octo/vault", Branch: "main", Path: "spaces/space/"}}
	if hasGitHubTarget(entries, cloud.Database{Provider: "github", SpaceID: "space", Repository: "octo/vault", Branch: "main", Path: "sneat/spaces/space/"}) {
		t.Fatal("distinct managed paths were deduplicated")
	}
	if !hasGitHubTarget(entries, cloud.Database{Provider: "github", SpaceID: "space", Repository: "OCTO/VAULT", Branch: "main", Path: "spaces/space/"}) {
		t.Fatal("same managed target was not deduplicated")
	}
	if !strings.HasPrefix(stableCatalogueID("server", "space", "https://vault.example", "db"), "db1") {
		t.Fatal("catalogue ID prefix changed")
	}
}
