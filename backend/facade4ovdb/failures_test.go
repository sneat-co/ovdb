package facade4ovdb

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
	"github.com/sneat-co/ovdb/backend/internal/faultdb"
	"github.com/sneat-co/ovdb/backend/migrate2ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-core-modules/spaceus/facade4spaceus"
	"github.com/sneat-co/sneat-core-modules/userus/dbo4userus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
	"github.com/sneat-co/sneat-go-core/sneatauth"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

var errTest = errors.New("unavailable")

// withoutDB is a context whose database cannot be opened after the given number
// of times.
func withoutDB(db dal.DB, after int) context.Context {
	return facade.WithSneatDBProvider(context.Background(), func(context.Context) (dal.DB, error) {
		if after--; after < 0 {
			return nil, errTest
		}
		return db, nil
	})
}

func setGitHubApp(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(const4ovdb.EnvGitHubAppID, "7")
	t.Setenv(const4ovdb.EnvGitHubAppPrivateKey, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
}

func testSpace(userID string) dbo4spaceus.SpaceEntry {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	space := dbo4spaceus.NewSpaceEntry(testSpaceID)
	space.Data.Type, space.Data.Status, space.Data.Title, space.Data.UserIDs = coretypes.SpaceTypeFamily, dbmodels.StatusActive, "Family", []string{userID}
	space.Data.CreatedAt, space.Data.CreatedBy, space.Data.UpdatedAt, space.Data.UpdatedBy, space.Data.Version = now, userID, now, userID, 1
	return space
}

// allowAnyInstallation makes the caller control every GitHub App installation.
func allowAnyInstallation(t *testing.T) {
	original := verifyInstallationControl
	t.Cleanup(func() { verifyInstallationControl = original })
	verifyInstallationControl = func(context.Context, string, int64, string) error { return nil }
}

func TestGrantsReportStorageFailures(t *testing.T) {
	mockSpaceMembershipResolver(t)
	allowAnyInstallation(t)
	space := dto4spaceus.SpaceRequest{SpaceID: testSpaceID}
	type run = func(ctx facade.ContextWithUser) error
	setServer := func(ctx facade.ContextWithUser) error {
		_, err := SetServerGrant(ctx, SetServerGrantRequest{SpaceRequest: space, HostURL: "https://vault.example/", DatabaseID: "db"})
		return err
	}
	setGitHub := func(ctx facade.ContextWithUser) error {
		_, err := SetGitHubGrant(ctx, SetGitHubGrantRequest{SpaceRequest: space, InstallationID: 1, Repo: "octo/vault"})
		return err
	}
	for name, tc := range map[string]struct{ seed, run run }{
		"set server":    {nil, setServer},
		"set GitHub":    {nil, setGitHub},
		"get server":    {setServer, func(ctx facade.ContextWithUser) error { _, err := GetServerGrant(ctx, space); return err }},
		"get GitHub":    {setGitHub, func(ctx facade.ContextWithUser) error { _, err := GetGitHubGrant(ctx, space); return err }},
		"revoke server": {setServer, func(ctx facade.ContextWithUser) error { _, err := RevokeServerGrant(ctx, space); return err }},
		"revoke GitHub": {setGitHub, func(ctx facade.ContextWithUser) error { _, err := RevokeGitHubGrant(ctx, space); return err }},
		"credentials": {nil, func(ctx facade.ContextWithUser) error {
			if err := DeleteUserOvdbCredentials(ctx, DeleteUserOvdbCredentialsRequest{SpaceID: testSpaceID}); err != nil {
				return fmt.Errorf("delete what is not there: %w", err)
			}
			if err := SetUserOvdbCredentials(ctx, SetUserOvdbCredentialsRequest{SpaceID: testSpaceID, Token: "t"}); err != nil {
				return err
			}
			return DeleteUserOvdbCredentials(ctx, DeleteUserOvdbCredentialsRequest{SpaceID: testSpaceID})
		}},
	} {
		if err := faultdb.Sweep(func() (dal.DB, func(dal.DB) error) {
			db := sneatcoretesting.NewInMemoryTestDB()
			if err := setCatalogueTestRecord(t.Context(), db, testSpace(adminUserID).Record); err != nil {
				t.Fatal(err)
			}
			user := func(db dal.DB) facade.ContextWithUser {
				return facade.NewContextWithUserID(facade.WithSneatDB(context.Background(), db), adminUserID)
			}
			if tc.seed != nil {
				if err := tc.seed(user(db)); err != nil {
					t.Fatal(err)
				}
			}
			return db, func(db dal.DB) error { return tc.run(user(db)) }
		}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestInvalidGrantIsNotSaved(t *testing.T) {
	stored := existingGrant()
	stored.CreatedBy = ""
	tx := &fakeTx{grantExists: true, grantData: stored}
	mockWorkers(t, tx)
	allowAnyInstallation(t)
	_, err := SetGitHubGrant(ctxWithUser(adminUserID), SetGitHubGrantRequest{SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID}, InstallationID: 1, Repo: "octo/vault"})
	if err == nil || !strings.Contains(err.Error(), "createdBy") || len(tx.setRecords) != 0 {
		t.Errorf("saved %d records, %v", len(tx.setRecords), err)
	}
}

func TestInvalidRequestsAreRefused(t *testing.T) {
	ctx := ctxWithUser(adminUserID)
	_, errSetServer := SetServerGrant(ctx, SetServerGrantRequest{})
	_, errRevokeServer := RevokeServerGrant(ctx, dto4spaceus.SpaceRequest{})
	_, errRevokeGitHub := RevokeGitHubGrant(ctx, dto4spaceus.SpaceRequest{})
	_, errMigrate := MigrateToGitHub(ctx, MigrateToGitHubRequest{})
	_, errVerify := VerifyGitHub(ctx, dto4spaceus.SpaceRequest{})
	_, errRefresh := RefreshGitHubExport(ctx, StatusGitHubExportRequest{})
	for name, err := range map[string]error{
		"set server": errSetServer, "revoke server": errRevokeServer, "revoke GitHub": errRevokeGitHub, "migrate": errMigrate, "verify": errVerify, "refresh export": errRefresh,
		"set credentials":    SetUserOvdbCredentials(ctx, SetUserOvdbCredentialsRequest{}),
		"delete credentials": DeleteUserOvdbCredentials(ctx, DeleteUserOvdbCredentialsRequest{}),
	} {
		if err == nil {
			t.Errorf("%s: an empty request was accepted", name)
		}
	}
	if err := (GitHubGrantResponse{}).Validate(); err != nil {
		t.Error(err)
	}
	if err := (ServerGrantResponse{}).Validate(); err != nil {
		t.Error(err)
	}
	if (GitHubGrantResponse{Grant: new(dbo4ovdb.GitHubGrantDbo)}).Validate() == nil || (ServerGrantResponse{Grant: new(dbo4ovdb.ServerGrantDbo)}).Validate() == nil {
		t.Error("a response with an empty grant is valid")
	}
}

type failingMembership struct{}

func (failingMembership) IsSpaceAdmin(context.Context, dal.ReadSession, coretypes.SpaceID, string) (bool, error) {
	return true, errTest
}

func (failingMembership) IsSpaceMember(context.Context, dal.ReadSession, coretypes.SpaceID, string) (bool, error) {
	return true, errTest
}

func TestAccessNeedsAKnownMembership(t *testing.T) {
	mockSpaceMembershipResolver(t)
	for name, check := range map[string]authorizer{"admin": checkUserIsSpaceAdmin, "member": checkUserIsSpaceMember} {
		ConfigureSpaceMembershipResolver(testSpaceMembershipResolver{})
		if err := check(t.Context(), nil, testSpaceID, ""); !errors.Is(err, facade.ErrUnauthorized) {
			t.Errorf("%s without a user: %v", name, err)
		}
		ConfigureSpaceMembershipResolver(failingMembership{})
		if err := check(t.Context(), nil, testSpaceID, adminUserID); !errors.Is(err, errTest) {
			t.Errorf("%s of unknown membership: %v", name, err)
		}
		ConfigureSpaceMembershipResolver(nil)
		if err := check(t.Context(), nil, testSpaceID, adminUserID); err == nil {
			t.Errorf("%s without a resolver was accepted", name)
		}
	}
}

func TestMigrationFailures(t *testing.T) {
	for name, edit := range map[string]func(){
		"token": func() {
			newTokenProvider = func(coretypes.SpaceID) (token4ovdb.TokenProvider, error) { return nil, errTest }
		},
		"repository": func() {
			newRepoAccess = func(*dbo4ovdb.GitHubGrantDbo, token4ovdb.TokenProvider) (*migrate2ovdb.RepoAccess, error) {
				return nil, errTest
			}
		},
		"database": func() { getSneatDB = func(context.Context) (dal.DB, error) { return nil, errTest } },
		"engine": func() {
			migrateRun = func(context.Context, coretypes.SpaceID, migrate2ovdb.SpaceReader, *migrate2ovdb.RepoAccess, migrate2ovdb.MigrateOptions) (migrate2ovdb.MigrateResult, error) {
				return migrate2ovdb.MigrateResult{}, errTest
			}
			verifyRun = func(context.Context, coretypes.SpaceID, migrate2ovdb.SpaceReader, *migrate2ovdb.RepoAccess) (migrate2ovdb.VerifyResult, error) {
				return migrate2ovdb.VerifyResult{}, errTest
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			mockWorkers(t, &fakeTx{grantExists: true, grantData: existingGrant()})
			mockMigrationSeams(t)
			edit()
			space := dto4spaceus.SpaceRequest{SpaceID: testSpaceID}
			if _, err := MigrateToGitHub(ctxWithUser(adminUserID), MigrateToGitHubRequest{SpaceRequest: space}); !errors.Is(err, errTest) {
				t.Errorf("migrate = %v", err)
			}
			if _, err := VerifyGitHub(ctxWithUser(adminUserID), space); !errors.Is(err, errTest) {
				t.Errorf("verify = %v", err)
			}
		})
	}
	if newSpaceReader(sneatcoretesting.NewInMemoryTestDB()) == nil {
		t.Error("no reader of a space")
	}
}

type verifierFunc func(code string, installationID int64, repo string) error

func (f verifierFunc) VerifyUserControlsInstallation(_ context.Context, code string, installationID int64, repo string) error {
	return f(code, installationID, repo)
}

func TestInstallationIsVerifiedOnceConfigured(t *testing.T) {
	t.Setenv(const4ovdb.EnvGitHubOAuthClientID, "id")
	t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, "")
	if err := defaultVerifyInstallationControl(t.Context(), "code", 1, "octo/vault"); err == nil {
		t.Error("a half configured verification was skipped")
	}
	t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, "secret")
	if err := defaultVerifyInstallationControl(t.Context(), "", 1, "octo/vault"); !errors.Is(err, facade.ErrBadRequest) {
		t.Errorf("without a code: %v", err)
	}
	for _, tc := range []struct{ got, want error }{
		{nil, nil},
		{fmt.Errorf("%w: 1", token4ovdb.ErrInstallationNotControlled), facade.ErrForbidden},
		{errTest, errTest},
	} {
		verifier := verifierFunc(func(code string, installationID int64, repo string) error {
			if code != "code" || installationID != 1 || repo != "octo/vault" {
				t.Errorf("verified %q, %d, %q", code, installationID, repo)
			}
			return tc.got
		})
		if err := verifyInstallation(t.Context(), verifier, "code", 1, "octo/vault"); !errors.Is(err, tc.want) {
			t.Errorf("verification %v = %v", tc.got, err)
		}
	}
}

func TestGitHubConnectionServiceConfiguration(t *testing.T) {
	ctx, _, _, _, spaceID := seededDatabaseCatalogue(t)
	mockSpaceMembershipResolver(t)
	for _, name := range []string{const4ovdb.EnvGitHubOAuthClientID, const4ovdb.EnvGitHubOAuthClientSecret, const4ovdb.EnvGitHubAppID, const4ovdb.EnvGitHubAppPrivateKey} {
		t.Setenv(name, "")
	}
	refused := func(what string) {
		t.Helper()
		if service, err := defaultGitHubConnectionService(ctx); err == nil || service != nil {
			t.Errorf("%s: service %v, %v", what, service, err)
		}
	}
	refused("no OAuth application")
	t.Setenv(const4ovdb.EnvGitHubOAuthClientID, "id")
	refused("half an OAuth application")
	t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, "secret")
	refused("no GitHub application")
	setGitHubApp(t)
	if service, err := newGitHubConnectionService(ctx); err != nil || service == nil {
		t.Fatalf("service %v, %v", service, err)
	}
	service, err := defaultGitHubConnectionService(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.AuthorizeSpaceAdmin(ctx, string(spaceID), adminUserID); err != nil {
		t.Errorf("an admin: %v", err)
	}
	if err = service.AuthorizeSpaceAdmin(ctx, string(spaceID), plainUserID); !errors.Is(err, facade.ErrForbidden) {
		t.Errorf("a member: %v", err)
	}
	if got, err := lookupGitHubConnectionForSpace(ctx, SneatAppApplicationID, string(spaceID)); err != nil || got.ID != "facade-connection" {
		t.Errorf("connection of the space = %+v, %v", got, err)
	}
	if _, err = lookupGitHubConnectionForSpace(withoutDB(nil, 0), SneatAppApplicationID, string(spaceID)); !errors.Is(err, errTest) {
		t.Errorf("lookup without a database: %v", err)
	}
	if _, err = defaultGitHubConnectionService(withoutDB(nil, 0)); !errors.Is(err, errTest) {
		t.Errorf("service without a database: %v", err)
	}
}

func TestRefreshOfAConnectionWithoutIdentity(t *testing.T) {
	mockWorkers(t, new(fakeTx))
	mockGitHubConnectionLookup(t, new(connection4ovdb.Connection), nil)
	if got, err := RefreshGitHubConnection(ctxWithUser(adminUserID), RefreshGitHubConnectionRequest{SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID}}); err == nil {
		t.Errorf("refreshed %+v", got)
	}
}

type failingSnapshotReader struct{ err error }

func (r failingSnapshotReader) ReadCompleteSpaceSnapshot(context.Context, string) (export4ovdb.Snapshot, error) {
	return export4ovdb.Snapshot{}, r.err
}

func TestGitHubExport(t *testing.T) {
	seeded, db, _, _, spaceID := seededDatabaseCatalogue(t)
	mockSpaceMembershipResolver(t)
	original := completeSnapshotReader
	t.Cleanup(func() { ConfigureCompleteSpaceSnapshotReader(original) })
	ConfigureCompleteSpaceSnapshotReader(failingSnapshotReader{errTest})
	t.Setenv(const4ovdb.EnvGitHubAppID, "")
	run := func(ctx context.Context, userID string, spaceID coretypes.SpaceID) (startErr, refreshErr error) {
		user, space := facade.NewContextWithUserID(ctx, userID), dto4spaceus.SpaceRequest{SpaceID: spaceID}
		_, startErr = StartGitHubExport(user, StartGitHubExportRequest{SpaceRequest: space, IdempotencyKey: "k"})
		_, refreshErr = RefreshGitHubExport(user, StatusGitHubExportRequest{SpaceRequest: space, ExportID: "missing"})
		return
	}
	if start, refresh := run(seeded, plainUserID, spaceID); !errors.Is(start, facade.ErrForbidden) || !errors.Is(refresh, facade.ErrForbidden) {
		t.Errorf("a member: %v; %v", start, refresh)
	}
	if start, refresh := run(seeded, adminUserID, spaceID); start == nil || refresh == nil {
		t.Errorf("without an application: %v; %v", start, refresh)
	}
	setGitHubApp(t)
	if start, refresh := run(seeded, adminUserID, "another"); !errors.Is(start, connection4ovdb.ErrConnectionNotFound) || !errors.Is(refresh, connection4ovdb.ErrConnectionNotFound) {
		t.Errorf("without a connection: %v; %v", start, refresh)
	}
	if start, refresh := run(seeded, adminUserID, spaceID); !errors.Is(start, errTest) || refresh == nil {
		t.Errorf("with a broken reader: %v; %v", start, refresh)
	}
	for after := range 2 {
		if _, err := defaultGitHubExportService(withoutDB(db, after)); !errors.Is(err, errTest) {
			t.Errorf("database fails after %d stores: %v", after, err)
		}
	}
	service, err := defaultGitHubExportService(seeded)
	if err != nil {
		t.Fatal(err)
	}
	if token, err := service.Provider.(*export4ovdb.GitHubProvider).Minter(t.Context(), 0, "octo/vault", nil); err == nil || !strings.Contains(err.Error(), "installationID") {
		t.Errorf("token of no installation = %q, %v", token, err)
	}
}

func TestCatalogueFailures(t *testing.T) {
	_, seeded, _, userID, spaceID := seededDatabaseCatalogue(t)
	all, err := (&databaseCatalogue{db: seeded}).List(t.Context(), userID, DatabaseCatalogueListRequest{})
	if err != nil || len(all.Databases) != 3 {
		t.Fatalf("list = %+v, %v", all, err)
	}
	id := all.Databases[0].ID
	for name, run := range map[string]func(DatabaseCatalogue) error{
		"list": func(c DatabaseCatalogue) error {
			_, err := c.List(t.Context(), userID, DatabaseCatalogueListRequest{})
			return err
		},
		"get": func(c DatabaseCatalogue) error { _, err := c.Get(t.Context(), userID, id); return err },
	} {
		for step := 1; ; step++ {
			db := &faultdb.Failing{DB: seeded, FailAt: step}
			err := run(&databaseCatalogue{db: db})
			if !db.Reached() {
				if err != nil || step < 4 {
					t.Errorf("%s: %v after %d operations", name, err, step)
				}
				break
			}
			if !errors.Is(err, ErrDatabaseCatalogueUnavailable) {
				t.Errorf("%s: operation %d failed: %v", name, step, err)
			}
		}
	}
	if _, err = NewDatabaseCatalogue(withoutDB(nil, 0)); !errors.Is(err, errTest) {
		t.Errorf("catalogue without a database: %v", err)
	}
	catalogue := &databaseCatalogue{db: seeded}
	for name, tc := range map[string]struct {
		userID  string
		request DatabaseCatalogueListRequest
		want    error
	}{
		"no user":       {"", DatabaseCatalogueListRequest{}, ErrDatabaseCatalogueInvalidRequest},
		"page size":     {userID, DatabaseCatalogueListRequest{PageSize: 101}, ErrDatabaseCatalogueInvalidRequest},
		"page token":    {userID, DatabaseCatalogueListRequest{PageToken: "%"}, ErrDatabaseCatalogueInvalidRequest},
		"unknown space": {userID, DatabaseCatalogueListRequest{Space: "another"}, ErrDatabaseCatalogueNotFound},
	} {
		if got, err := catalogue.List(t.Context(), tc.userID, tc.request); !errors.Is(err, tc.want) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	for _, id := range []string{"x", stableCatalogueID("server", string(spaceID), "other")} {
		if got, err := catalogue.Get(t.Context(), userID, id); !errors.Is(err, ErrDatabaseCatalogueNotFound) {
			t.Errorf("get %s: %+v, %v", id, got, err)
		}
	}
}

func TestCatalogueOfThePersonalSpace(t *testing.T) {
	_, db, _, userID, spaceID := seededDatabaseCatalogue(t)
	catalogue := &databaseCatalogue{db: db}
	personal := DatabaseCatalogueListRequest{Space: "personal"}
	if got, err := catalogue.List(t.Context(), userID, personal); err != nil || len(got.Databases) != 3 {
		t.Errorf("personal = %+v, %v", got, err)
	}
	user := dbo4userus.NewUserEntry(userID)
	if err := db.Get(t.Context(), user.Record); err != nil {
		t.Fatal(err)
	}
	user.Data.Spaces[string(spaceID)].Type = coretypes.SpaceTypeFamily
	if err := setCatalogueTestRecord(t.Context(), db, user.Record); err != nil {
		t.Fatal(err)
	}
	if got, err := catalogue.List(t.Context(), userID, personal); !errors.Is(err, ErrDatabaseCatalogueNotFound) {
		t.Errorf("without a personal space = %+v, %v", got, err)
	}
}

// One registration that cannot be shown must not hide all the others.
func TestUnsafeRegistrationsAreLeftOut(t *testing.T) {
	_, db, _, userID, spaceID := seededDatabaseCatalogue(t)
	server := dal4ovdb.NewServerGrantEntry(spaceID)
	server.Data.HostURL, server.Data.DatabaseID, server.Data.Status = "https://vault.example/?token=x", "db", dbo4ovdb.GrantStatusActive
	server.Data.CreatedAt, server.Data.CreatedBy = time.Now(), userID
	if err := setCatalogueTestRecord(t.Context(), db, server.Record); err != nil {
		t.Fatal(err)
	}
	got, err := (&databaseCatalogue{db: db}).List(t.Context(), userID, DatabaseCatalogueListRequest{})
	if err != nil || len(got.Databases) != 2 || got.Databases[0].Provider != "github" || got.Databases[1].Provider != "github" {
		t.Errorf("list = %+v, %v", got, err)
	}
}

func TestCataloguePagesOverManySpaces(t *testing.T) {
	_, db, _, userID, _ := seededDatabaseCatalogue(t)
	user := dbo4userus.NewUserEntry(userID)
	if err := db.Get(t.Context(), user.Record); err != nil {
		t.Fatal(err)
	}
	// "facadepersonal" is after the deleted spaces and before the last one.
	add := func(id string) {
		user.Data.SpaceIDs = append(user.Data.SpaceIDs, id)
		user.Data.Spaces[id] = &dbo4userus.UserSpaceBrief{SpaceBrief: dbo4spaceus.SpaceBrief{Type: coretypes.SpaceTypeFamily, Title: id, Status: dbmodels.StatusActive}, UserContactID: "c", Roles: []string{"member"}}
	}
	for i := range maxCatalogueCandidateSpacesPerPage {
		add(fmt.Sprintf("deleted%02d", i))
	}
	add("zlast")
	if err := setCatalogueTestRecord(t.Context(), db, user.Record); err != nil {
		t.Fatal(err)
	}
	catalogue := &databaseCatalogue{db: db}
	list := func(token string, size int) (ids []string, next string) {
		t.Helper()
		got, err := catalogue.List(t.Context(), userID, DatabaseCatalogueListRequest{PageToken: token, PageSize: size})
		if err != nil {
			t.Fatal(err)
		}
		for _, database := range got.Databases {
			ids = append(ids, database.ID)
		}
		return ids, got.NextPageToken
	}
	first, next := list("", 0)
	if len(first) != 0 || next == "" {
		t.Fatalf("first page = %v, %q", first, next)
	}
	all, end := list(next, 0)
	if len(all) != 3 || end != "" {
		t.Fatalf("second page = %v, %q", all, end)
	}
	if got, _ := list(cataloguePageToken("", "facade", ""), 1); len(got) != 1 || got[0] != all[0] {
		t.Errorf("page after a space that is gone = %v", got)
	}
	if got, end := list(cataloguePageToken("", "zz", ""), 0); len(got) != 0 || end != "" {
		t.Errorf("page after the last space = %v, %q", got, end)
	}
}

func TestCatalogueStatusesAndIDs(t *testing.T) {
	if githubConnectionStatus(connection4ovdb.OnboardingDisconnected) != dbo4ovdb.GrantStatusRevoked || githubConnectionStatus(connection4ovdb.OnboardingFailed) != dbo4ovdb.GrantStatusBroken {
		t.Error("a lost connection is not shown as such")
	}
	spaces, _, _, err := catalogueCandidateSpaces(&dbo4userus.UserDbo{Spaces: map[string]*dbo4userus.UserSpaceBrief{"not valid!": nil, "space1": nil}}, "")
	if err != nil || len(spaces) != 1 || spaces[0] != "space1" {
		t.Errorf("candidate spaces = %v, %v", spaces, err)
	}
	id := stableCatalogueID("server", "space1")
	for name, id := range map[string]string{
		"prefix": "xx" + id[2:],
		"space":  "db1002!!" + strings.Repeat("A", 43),
		"digest": id[:len(id)-1] + "!",
		"empty":  "",
	} {
		if space, ok := catalogueIDSpace(id); ok {
			t.Errorf("%s: %q has space %q", name, id, space)
		}
	}
}

func TestDemoServiceConfigurationFailures(t *testing.T) {
	ctx := facade.WithSneatDB(context.Background(), sneatcoretesting.NewInMemoryTestDB())
	for name, change := range map[string]func(*DemoServiceConfig){
		"account": func(c *DemoServiceConfig) { c.CloudflareAccountID = "" },
		"control": func(c *DemoServiceConfig) { c.ControlSecret = "" },
	} {
		config := validDemoServiceConfig()
		change(&config)
		if service, err := NewConfiguredDemoSessions(ctx, config); err == nil || service != nil {
			t.Errorf("%s: %v, %v", name, service, err)
		}
	}
	if _, err := NewConfiguredDemoSessions(withoutDB(nil, 0), validDemoServiceConfig()); !errors.Is(err, errTest) {
		t.Errorf("without a database: %v", err)
	}
	service, err := NewConfiguredDemoSessions(ctx, validDemoServiceConfig()) // not enabled
	if err != nil {
		t.Fatal(err)
	}
	if got, err := service.Create(ctx, "owner", DemoSessionRequest{RequestID: "r", LocalPort: 6832, OriginToken: "o"}); err == nil {
		t.Errorf("created %+v", got)
	}
	if got, err := service.Get(ctx, "owner", "space1"); err == nil {
		t.Errorf("got %+v", got)
	}
}

// TestDemoSpaceOfANewUser fails every storage operation of the first demo of a
// user without a profile.
func TestDemoSpaceOfANewUser(t *testing.T) {
	facade4spaceus.RegisterContactusSpaceContributor(demoNoopContactusContributor{})
	t.Cleanup(func() { facade4spaceus.RegisterContactusSpaceContributor(nil) })
	mockSpaceMembershipResolver(t)
	mockDemoFirebaseUser(t, validDemoFirebaseUser(adminUserID), nil)
	for step := 1; ; step++ {
		db := &faultdb.Failing{DB: sneatcoretesting.NewInMemoryTestDB(), FailAt: step}
		ctx := facade.NewContextWithUserID(trustedDemoProfileContext(db), adminUserID)
		spaceID, err := registeredDemoSpaceCreator{}.EnsureDemoSpace(ctx, adminUserID, "ovdb-demo-sneat-space")
		if !db.Reached() {
			if err != nil || spaceID == "" || step < 10 {
				t.Errorf("space %q, %v after %d operations", spaceID, err, step)
			}
			break
		}
		// The space module does not keep the cause of every failure.
		if err == nil || spaceID != "" {
			t.Errorf("operation %d failed: space %q, %v", step, spaceID, err)
		}
	}
	if err := ensureDemoPlatformProfile(withoutDB(nil, 0), adminUserID); !errors.Is(err, errTest) {
		t.Errorf("without a database: %v", err)
	}
}

func TestDemoProfileOfAPhoneUser(t *testing.T) {
	db := sneatcoretesting.NewInMemoryTestDB()
	user := validDemoFirebaseUser("phone-user")
	user.ProviderUserInfo = []*sneatauth.AuthProviderUserInfo{nil, {ProviderID: "google.com"}, {ProviderID: "phone", PhoneNumber: "+15550100"}}
	mockDemoFirebaseUser(t, user, nil)
	if err := ensureDemoPlatformProfile(trustedDemoProfileContext(db), "phone-user"); err != nil {
		t.Fatal(err)
	}
	profile := dbo4userus.NewUserEntry("phone-user")
	if err := db.Get(t.Context(), profile.Record); err != nil {
		t.Fatal(err)
	}
	if len(profile.Data.Accounts) != 1 || !strings.Contains(profile.Data.Accounts[0], "+15550100") {
		t.Errorf("accounts = %v", profile.Data.Accounts)
	}
}

// The operations fail before Neon is called: the user has no sandbox.
func TestWritableSandboxOfARegisteredUser(t *testing.T) {
	seeded, db, _, userID, _ := seededDatabaseCatalogue(t)
	sandbox, err := NewConfiguredWritableSandbox(seeded, WritableSandboxConfig{Enabled: true, NeonAPIKey: "k", NeonProjectID: "p", NeonSourceBranchID: "b", NeonAdminRole: "owner", NeonWriterPasswordKey: strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context) map[string]error {
		_, errCreate := sandbox.Create(ctx, userID, "not a key!")
		_, errGet := sandbox.Get(ctx, userID)
		_, errExecute := sandbox.Execute(ctx, userID, "chinook", "SELECT 1", nil)
		return map[string]error{"create": errCreate, "get": errGet, "execute": errExecute, "delete": sandbox.Delete(ctx, userID)}
	}
	for name, err := range run(facade.NewContextWithUserID(seeded, userID)) {
		if err == nil || errors.Is(err, ErrRegisteredSandboxUserRequired) {
			t.Errorf("%s: %v", name, err)
		}
	}
	failing := facade.WithSneatDB(context.Background(), &faultdb.Failing{DB: db, FailAt: 1})
	if err = requireRegisteredSandboxOwner(facade.NewContextWithUserID(failing, userID), userID); !errors.Is(err, faultdb.ErrInjected) {
		t.Errorf("unreadable profile: %v", err)
	}
	if err = sandbox.SweepExpired(seeded, 10); err != nil {
		t.Errorf("sweep = %v", err)
	}
}
