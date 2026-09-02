package api4ovdb

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	cloud "github.com/openvaultdb/openvaultdb-go/cloud"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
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

type fakeDatabaseCatalogue struct {
	listRequest facade4ovdb.DatabaseCatalogueListRequest
	listUserID  string
	getUserID   string
	getID       string
	listResult  cloud.ListDatabasesResponse
	getResult   cloud.GetDatabaseResponse
	err         error
}

func (f *fakeDatabaseCatalogue) List(_ context.Context, userID string, request facade4ovdb.DatabaseCatalogueListRequest) (cloud.ListDatabasesResponse, error) {
	f.listUserID, f.listRequest = userID, request
	return f.listResult, f.err
}

func (f *fakeDatabaseCatalogue) Get(_ context.Context, userID, id string) (cloud.GetDatabaseResponse, error) {
	f.getUserID, f.getID = userID, id
	return f.getResult, f.err
}

func withDatabaseCatalogue(t *testing.T, catalogue facade4ovdb.DatabaseCatalogue, err error) {
	t.Helper()
	original := newDatabaseCatalogue
	t.Cleanup(func() { newDatabaseCatalogue = original })
	newDatabaseCatalogue = func(context.Context) (facade4ovdb.DatabaseCatalogue, error) { return catalogue, err }
}

func catalogueRequest(method, target, scope string) *http.Request {
	request := httptest.NewRequest(method, target, nil)
	request.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	request.Header.Set("Authorization", "Bearer device-token")
	return request
}

func TestCloudDatabaseHTTPRequiresScopeAndReturnsSafeEnvelope(t *testing.T) {
	setDeviceAuthProxySecret(t)
	service := &fakeDeviceAuthService{userInfo: deviceauth4ovdb.UserInfoResponse{Subject: "user-1", Scope: deviceauth4ovdb.ScopeAccountRead + " " + deviceauth4ovdb.ScopeDatabasesRead}}
	withDeviceAuthService(t, service)
	catalogue := &fakeDatabaseCatalogue{listResult: cloud.ListDatabasesResponse{Databases: []cloud.Database{{ID: "db_123", Name: "Personal", SpaceID: "space-1", SpaceType: "personal", Provider: "server", Status: "active", ServerURL: "https://server.example", ServerDatabaseID: "private"}}}}
	withDatabaseCatalogue(t, catalogue, nil)

	recorder := httptest.NewRecorder()
	httpGetCloudDatabases(recorder, catalogueRequest(http.MethodGet, "/v0/ovdb/cloud/databases?space=personal&pageSize=1", service.userInfo.Scope))
	if recorder.Code != http.StatusOK {
		t.Fatalf("list = %d %s", recorder.Code, recorder.Body.String())
	}
	if catalogue.listUserID != "user-1" || catalogue.listRequest.Space != "personal" || catalogue.listRequest.PageSize != 1 {
		t.Fatalf("catalogue request = user=%q request=%+v", catalogue.listUserID, catalogue.listRequest)
	}
	if recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("unsafe response headers: %+v", recorder.Header())
	}

	service.userInfo.Scope = deviceauth4ovdb.ScopeAccountRead
	forbidden := httptest.NewRecorder()
	httpGetCloudDatabases(forbidden, catalogueRequest(http.MethodGet, "/v0/ovdb/cloud/databases", service.userInfo.Scope))
	if forbidden.Code != http.StatusForbidden || !strings.Contains(forbidden.Body.String(), "insufficient_scope") || !strings.Contains(forbidden.Body.String(), "databases:read") {
		t.Fatalf("missing scope = %d %s", forbidden.Code, forbidden.Body.String())
	}
	if catalogue.listRequest.PageSize != 1 { // unchanged: forbidden requests do not enter the catalogue.
		t.Fatal("insufficient-scope request reached catalogue")
	}
}

func TestCloudDatabaseHTTPMapsInvalidTokenAndUnavailableDetailSafely(t *testing.T) {
	setDeviceAuthProxySecret(t)
	service := &fakeDeviceAuthService{err: deviceauth4ovdb.ErrInvalidToken}
	withDeviceAuthService(t, service)
	invalid := httptest.NewRecorder()
	httpGetCloudDatabase(invalid, catalogueRequest(http.MethodGet, "/v0/ovdb/cloud/database?id=db_123", ""))
	if invalid.Code != http.StatusUnauthorized || !strings.Contains(invalid.Body.String(), "invalid_token") {
		t.Fatalf("invalid token = %d %s", invalid.Code, invalid.Body.String())
	}

	service.err = nil
	service.userInfo = deviceauth4ovdb.UserInfoResponse{Subject: "user-1", Scope: deviceauth4ovdb.ScopeDatabasesRead}
	withDatabaseCatalogue(t, &fakeDatabaseCatalogue{err: facade4ovdb.ErrDatabaseCatalogueNotFound}, nil)
	missing := httptest.NewRecorder()
	httpGetCloudDatabase(missing, catalogueRequest(http.MethodGet, "/v0/ovdb/cloud/database?id=db_123", service.userInfo.Scope))
	if missing.Code != http.StatusNotFound || !strings.Contains(missing.Body.String(), "not_found") || strings.Contains(missing.Body.String(), "space-1") {
		t.Fatalf("missing detail = %d %s", missing.Code, missing.Body.String())
	}

	withDatabaseCatalogue(t, nil, errors.New("database offline: credential=secret"))
	unavailable := httptest.NewRecorder()
	httpGetCloudDatabase(unavailable, catalogueRequest(http.MethodGet, "/v0/ovdb/cloud/database?id=db_123", service.userInfo.Scope))
	if unavailable.Code != http.StatusServiceUnavailable || strings.Contains(unavailable.Body.String(), "secret") {
		t.Fatalf("unavailable detail leaked internals = %d %s", unavailable.Code, unavailable.Body.String())
	}
}

func TestCloudDatabaseHTTPJourneyReadsPersistedRegistrationsAndRechecksMembership(t *testing.T) {
	const userID = "catalogue-user"
	spaceID := coretypes.SpaceID("personalspace")
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	requestContext := facade.WithSneatDB(context.Background(), db)
	seedCataloguePersistence(t, requestContext, db, userID, spaceID)
	setDeviceAuthProxySecret(t)
	withDeviceAuthService(t, &fakeDeviceAuthService{userInfo: deviceauth4ovdb.UserInfoResponse{Subject: userID, Scope: deviceauth4ovdb.ScopeDatabasesRead}})

	request := catalogueRequest(http.MethodGet, "/v0/ovdb/cloud/databases?space=personal", deviceauth4ovdb.ScopeDatabasesRead).WithContext(requestContext)
	first := httptest.NewRecorder()
	httpGetCloudDatabases(first, request)
	if first.Code != http.StatusOK {
		t.Fatalf("persisted list = %d %s", first.Code, first.Body.String())
	}
	var response cloud.ListDatabasesResponse
	if err := json.NewDecoder(first.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if len(response.Databases) != 3 || response.Databases[0].Provider == "" || response.Databases[1].Provider == "" || response.Databases[2].Provider == "" {
		t.Fatalf("persisted registrations = %+v", response.Databases)
	}
	githubTargets := make(map[string]string)
	for _, database := range response.Databases {
		if strings.Contains(database.ServerURL, "secret") || database.ID == "" || database.SpaceID != string(spaceID) {
			t.Fatalf("unsafe persisted projection: %+v", database)
		}
		if database.Provider == "github" {
			githubTargets[database.Path] = database.ID
		}
	}
	if len(githubTargets) != 2 || githubTargets["spaces/"+string(spaceID)+"/"] == "" || githubTargets["sneat/spaces/"+string(spaceID)+"/"] == "" || githubTargets["spaces/"+string(spaceID)+"/"] == githubTargets["sneat/spaces/"+string(spaceID)+"/"] {
		t.Fatalf("legacy and current GitHub targets must remain distinct: %+v", githubTargets)
	}

	// The user document remains intentionally stale. The root Space membership is
	// the authority and must suppress registrations after removal.
	space := dbo4spaceus.NewSpaceEntry(spaceID)
	if err := db.Get(requestContext, space.Record); err != nil {
		t.Fatal(err)
	}
	space.Data.UserIDs = []string{"other-user"}
	if err := setCatalogueRecord(requestContext, db, space.Record); err != nil {
		t.Fatal(err)
	}
	removed := httptest.NewRecorder()
	httpGetCloudDatabases(removed, request)
	if removed.Code != http.StatusNotFound || strings.Contains(removed.Body.String(), "vault") {
		t.Fatalf("stale membership result = %d %s", removed.Code, removed.Body.String())
	}
}

func TestCloudDatabaseAuthenticatedSubjectWithoutCoreProfileIsEmpty(t *testing.T) {
	const userID = "device-only-user"
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	requestContext := facade.WithSneatDB(context.Background(), db)
	setDeviceAuthProxySecret(t)
	withDeviceAuthService(t, &fakeDeviceAuthService{userInfo: deviceauth4ovdb.UserInfoResponse{Subject: userID, Scope: deviceauth4ovdb.ScopeDatabasesRead}})

	list := httptest.NewRecorder()
	httpGetCloudDatabases(list, catalogueRequest(http.MethodGet, "/v0/ovdb/cloud/databases", deviceauth4ovdb.ScopeDatabasesRead).WithContext(requestContext))
	if list.Code != http.StatusOK {
		t.Fatalf("device-only list = %d %s", list.Code, list.Body.String())
	}
	var response cloud.ListDatabasesResponse
	if err := json.NewDecoder(list.Body).Decode(&response); err != nil || len(response.Databases) != 0 || response.NextPageToken != "" {
		t.Fatalf("device-only list response = %+v %v", response, err)
	}

	// This is syntactically a catalogue ID for a valid Space ID. Its absence is
	// deliberately indistinguishable from an inaccessible registration.
	missingID := "db1003cDE" + strings.Repeat("A", 43)
	detail := httptest.NewRecorder()
	httpGetCloudDatabase(detail, catalogueRequest(http.MethodGet, "/v0/ovdb/cloud/database?id="+missingID, deviceauth4ovdb.ScopeDatabasesRead).WithContext(requestContext))
	if detail.Code != http.StatusNotFound {
		t.Fatalf("device-only detail = %d %s", detail.Code, detail.Body.String())
	}
}

func TestCloudDatabaseKeysetContinuationSurvivesDeletedPriorTarget(t *testing.T) {
	const userID = "keyset-user"
	spaceID := coretypes.SpaceID("keysetspace")
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	ctx := facade.WithSneatDB(context.Background(), db)
	seedCataloguePersistence(t, ctx, db, userID, spaceID)
	catalogue, err := facade4ovdb.NewDatabaseCatalogue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, err := catalogue.List(ctx, userID, facade4ovdb.DatabaseCatalogueListRequest{PageSize: 1})
	if err != nil || len(first.Databases) != 1 || first.NextPageToken == "" {
		t.Fatalf("first keyset page = %+v %v", first, err)
	}
	deleteCatalogueTarget(t, ctx, db, spaceID, first.Databases[0])
	next, err := catalogue.List(ctx, userID, facade4ovdb.DatabaseCatalogueListRequest{PageSize: 1, PageToken: first.NextPageToken})
	if err != nil || len(next.Databases) != 1 || next.Databases[0].ID == first.Databases[0].ID {
		t.Fatalf("continuation after deletion = %+v %v", next, err)
	}
}

func TestCloudDatabaseCandidateBudgetReturnsEmptyPageWithContinuation(t *testing.T) {
	const userID = "budget-user"
	spaceID := coretypes.SpaceID("zbudgetreal")
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	ctx := facade.WithSneatDB(context.Background(), db)
	seedCataloguePersistence(t, ctx, db, userID, spaceID)
	user := dbo4userus.NewUserEntry(userID)
	if err := db.Get(ctx, user.Record); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		staleSpaceID := fmt.Sprintf("aempty%03d", i)
		user.Data.SpaceIDs = append(user.Data.SpaceIDs, staleSpaceID)
		brief := *user.Data.Spaces[string(spaceID)]
		user.Data.Spaces[staleSpaceID] = &brief
	}
	if err := setCatalogueRecord(ctx, db, user.Record); err != nil {
		t.Fatal(err)
	}
	catalogue, err := facade4ovdb.NewDatabaseCatalogue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, err := catalogue.List(ctx, userID, facade4ovdb.DatabaseCatalogueListRequest{PageSize: 1})
	if err != nil || len(first.Databases) != 0 || first.NextPageToken == "" {
		t.Fatalf("candidate-budget page = %+v %v", first, err)
	}
	next, err := catalogue.List(ctx, userID, facade4ovdb.DatabaseCatalogueListRequest{PageSize: 1, PageToken: first.NextPageToken})
	if err != nil || len(next.Databases) != 1 {
		t.Fatalf("candidate-budget continuation = %+v %v", next, err)
	}
}

func TestCloudDatabaseRetryDoesNotLeakPriorMembership(t *testing.T) {
	const userID = "retry-user"
	spaceID := coretypes.SpaceID("retryspace")
	baseDB := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	ctx := facade.WithSneatDB(context.Background(), baseDB)
	seedCataloguePersistence(t, ctx, baseDB, userID, spaceID)
	normalCatalogue, err := facade4ovdb.NewDatabaseCatalogue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	list, err := normalCatalogue.List(ctx, userID, facade4ovdb.DatabaseCatalogueListRequest{PageSize: 1})
	if err != nil || len(list.Databases) != 1 {
		t.Fatalf("seed catalogue = %+v %v", list, err)
	}
	retryDB := &retryingReadonlyDB{DB: baseDB, afterFirst: func() {
		space := dbo4spaceus.NewSpaceEntry(spaceID)
		if getErr := baseDB.Get(ctx, space.Record); getErr != nil {
			t.Fatalf("get space during retry: %v", getErr)
		}
		space.Data.UserIDs = []string{"removed-user"}
		if setErr := setCatalogueRecord(ctx, baseDB, space.Record); setErr != nil {
			t.Fatalf("remove membership during retry: %v", setErr)
		}
	}}
	retryCatalogue, err := facade4ovdb.NewDatabaseCatalogue(facade.WithSneatDB(context.Background(), retryDB))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = retryCatalogue.Get(context.Background(), userID, list.Databases[0].ID); !errors.Is(err, facade4ovdb.ErrDatabaseCatalogueNotFound) {
		t.Fatalf("retried membership result = %v", err)
	}
}

func TestCloudDatabasePublicJourneyUsesRealTokensAndCurrentMembership(t *testing.T) {
	const userID = "real-token-user"
	spaceID := coretypes.SpaceID("realpersonal")
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	ctx := facade.WithSneatDB(context.Background(), db)
	seedCataloguePersistence(t, ctx, db, userID, spaceID)
	t.Setenv(const4ovdb.EnvDeviceAuthPepper, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	t.Setenv(const4ovdb.EnvDeviceAuthPublicOrigin, "https://cloud.openvaultdb.test")
	t.Setenv(const4ovdb.EnvDeviceAuthProxySecret, "test-proxy-secret")
	auth, err := facade4ovdb.NewDeviceAuthService(ctx)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(scopes []string) string {
		t.Helper()
		started, startErr := auth.Start(ctx, deviceauth4ovdb.ClientIDOvdbCLI, scopes, deviceauth4ovdb.DeviceInfo{Name: "Journey test"})
		if startErr != nil {
			t.Fatal(startErr)
		}
		if decideErr := auth.Decide(ctx, started.UserCode, userID, deviceauth4ovdb.DecisionApprove); decideErr != nil {
			t.Fatal(decideErr)
		}
		response, outcome, exchangeErr := auth.Exchange(ctx, deviceauth4ovdb.ClientIDOvdbCLI, started.DeviceCode)
		if exchangeErr != nil || outcome != deviceauth4ovdb.ExchangeIssued {
			t.Fatalf("exchange = %+v %s %v", response, outcome, exchangeErr)
		}
		return response.AccessToken
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		request = request.WithContext(facade.WithSneatDB(request.Context(), db))
		request.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/api/databases":
			httpGetCloudDatabases(w, request)
		case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/api/databases/"):
			id := strings.TrimPrefix(request.URL.Path, "/api/databases/")
			query := request.URL.Query()
			query.Set("id", id)
			request.URL.RawQuery = query.Encode()
			httpGetCloudDatabase(w, request)
		default:
			writeOAuthError(w, "not_found", "That API route is unavailable.", http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := cloud.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	accountOnly := issue([]string{deviceauth4ovdb.ScopeAccountRead})
	if _, err = client.ListDatabases(ctx, accountOnly, cloud.ListDatabasesRequest{}); !cloudErrorIs(err, http.StatusForbidden, "insufficient_scope") {
		t.Fatalf("account-only list error = %v", err)
	}
	accessToken := issue([]string{deviceauth4ovdb.ScopeAccountRead, deviceauth4ovdb.ScopeDatabasesRead})
	list, err := client.ListDatabases(ctx, accessToken, cloud.ListDatabasesRequest{Space: "personal", PageSize: 1})
	if err != nil || len(list.Databases) != 1 || list.NextPageToken == "" {
		t.Fatalf("first keyset page = %+v %v", list, err)
	}
	databaseByID := map[string]cloud.Database{list.Databases[0].ID: list.Databases[0]}
	for list.NextPageToken != "" {
		list, err = client.ListDatabases(ctx, accessToken, cloud.ListDatabasesRequest{Space: "personal", PageSize: 1, PageToken: list.NextPageToken})
		if err != nil || len(list.Databases) != 1 {
			t.Fatalf("continued keyset page = %+v %v", list, err)
		}
		databaseByID[list.Databases[0].ID] = list.Databases[0]
	}
	if len(databaseByID) != 3 {
		t.Fatalf("keyset pages = %+v", databaseByID)
	}
	var databaseID string
	for id := range databaseByID {
		databaseID = id
		break
	}
	if _, err = client.GetDatabase(ctx, accessToken, databaseID); err != nil {
		t.Fatalf("real-token detail = %v", err)
	}
	if err = auth.Revoke(ctx, accessToken); err != nil {
		t.Fatal(err)
	}
	if _, err = client.ListDatabases(ctx, accessToken, cloud.ListDatabasesRequest{}); !cloudErrorIs(err, http.StatusUnauthorized, "invalid_token") {
		t.Fatalf("revoked list error = %v", err)
	}

	accessToken = issue([]string{deviceauth4ovdb.ScopeAccountRead, deviceauth4ovdb.ScopeDatabasesRead})
	space := dbo4spaceus.NewSpaceEntry(spaceID)
	if err = db.Get(ctx, space.Record); err != nil {
		t.Fatal(err)
	}
	space.Data.UserIDs = []string{"different-user"}
	if err = setCatalogueRecord(ctx, db, space.Record); err != nil {
		t.Fatal(err)
	}
	if _, err = client.ListDatabases(ctx, accessToken, cloud.ListDatabasesRequest{Space: "personal"}); !cloudErrorIs(err, http.StatusNotFound, "not_found") {
		t.Fatalf("removed-member list error = %v", err)
	}
	if _, err = client.GetDatabase(ctx, accessToken, databaseID); !cloudErrorIs(err, http.StatusNotFound, "not_found") {
		t.Fatalf("removed-member detail error = %v", err)
	}
}

func cloudErrorIs(err error, status int, code string) bool {
	var apiError *cloud.APIError
	return errors.As(err, &apiError) && apiError.StatusCode == status && apiError.Code == code
}

func seedCataloguePersistence(t *testing.T, ctx context.Context, db dal.DB, userID string, spaceID coretypes.SpaceID) {
	t.Helper()
	now := time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC)
	user := dbo4userus.NewUserEntry(userID)
	user.Data.ContactBase = briefs4contactus.ContactBase{
		ContactBrief: briefs4contactus.ContactBrief{Type: briefs4contactus.ContactTypePerson, Gender: "unknown", AgeGroup: "unknown", Names: &person.NameFields{FirstName: "Catalogue", LastName: "User"}},
		Status:       dbmodels.StatusActive,
	}
	user.Data.CreatedAt, user.Data.CreatedBy, user.Data.UpdatedAt, user.Data.UpdatedBy, user.Data.Version = now, userID, now, userID, 1
	user.Data.CountryID = with.UnknownCountryID
	user.Data.Created.Client.HostOrApp = "test"
	user.Data.Created.Client.RemoteAddr = "127.0.0.1"
	user.Data.SpaceIDs = []string{string(spaceID)}
	user.Data.Spaces = map[string]*dbo4userus.UserSpaceBrief{string(spaceID): {SpaceBrief: dbo4spaceus.SpaceBrief{Type: coretypes.SpaceTypePersonal, Status: dbmodels.StatusActive}, UserContactID: "contact-1", Roles: []string{const4contactus.SpaceMemberRoleOwner}}}
	if err := setCatalogueRecord(ctx, db, user.Record); err != nil {
		t.Fatalf("set user: %v", err)
	}
	space := dbo4spaceus.NewSpaceEntry(spaceID)
	space.Data.Type, space.Data.Status, space.Data.UserIDs = coretypes.SpaceTypePersonal, dbmodels.StatusActive, []string{userID}
	space.Data.CreatedAt, space.Data.CreatedBy, space.Data.UpdatedAt, space.Data.UpdatedBy, space.Data.Version = now, userID, now, userID, 1
	if err := setCatalogueRecord(ctx, db, space.Record); err != nil {
		t.Fatalf("set space: %v", err)
	}
	server := dal4ovdb.NewServerGrantEntry(spaceID)
	server.Data.HostURL, server.Data.DatabaseID, server.Data.Status = "https://vault.example", "personal", dbo4ovdb.GrantStatusActive
	server.Data.CreatedAt, server.Data.CreatedBy, server.Data.UpdatedAt, server.Data.UpdatedBy = now, userID, now, userID
	if err := setCatalogueRecord(ctx, db, server.Record); err != nil {
		t.Fatalf("set server grant: %v", err)
	}
	store, err := dal4ovdb.NewConnectionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = store.EnsureConnection(ctx, &connection4ovdb.Connection{ID: "connection-1", ApplicationID: facade4ovdb.SneatAppApplicationID, CreatedByUserID: userID, InstallationID: 1, RepositoryID: 1, Owner: "octo", Name: "vault", Branch: "main", SpaceIDs: []string{string(spaceID)}, Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingReady, ProfilePreexisting: true, DefaultHeadSHA: "head", CheckedHeadSHA: "head", CheckConclusion: connection4ovdb.CheckSuccess}, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatalf("set GitHub connection: %v", err)
	}
	grant := dal4ovdb.NewGitHubGrantEntry(spaceID)
	grant.Data.InstallationID, grant.Data.Repo, grant.Data.Branch, grant.Data.Status = 1, "Octo/Vault", "main", dbo4ovdb.GitHubGrantStatusActive
	grant.Data.CreatedAt, grant.Data.CreatedBy = now, userID
	if err := setCatalogueRecord(ctx, db, grant.Record); err != nil {
		t.Fatalf("set legacy GitHub grant: %v", err)
	}
}

func setCatalogueRecord(ctx context.Context, db dal.DB, value record.Record) error {
	return db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, value)
	})
}

func deleteCatalogueTarget(t *testing.T, ctx context.Context, db dal.DB, spaceID coretypes.SpaceID, database cloud.Database) {
	t.Helper()
	var key *record.Key
	switch database.Provider {
	case "server":
		key = dal4ovdb.NewServerGrantEntry(spaceID).Record.Key()
	case "github":
		if database.Path == "spaces/"+string(spaceID)+"/" {
			key = dal4ovdb.NewGitHubGrantEntry(spaceID).Record.Key()
		} else {
			key = record.NewKeyWithID("ovdbConnections", "connection-1")
		}
	default:
		t.Fatalf("unknown catalogue provider %q", database.Provider)
	}
	if err := db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Delete(ctx, key)
	}); err != nil {
		t.Fatalf("delete prior target: %v", err)
	}
}

type retryingReadonlyDB struct {
	dal.DB
	afterFirst func()
}

func (db *retryingReadonlyDB) RunReadonlyTransaction(ctx context.Context, worker dal.ROTxWorker, options ...dal.TransactionOption) error {
	if err := db.DB.RunReadonlyTransaction(ctx, worker, options...); err != nil {
		return err
	}
	if db.afterFirst == nil {
		return nil
	}
	afterFirst := db.afterFirst
	db.afterFirst = nil
	afterFirst()
	return db.DB.RunReadonlyTransaction(ctx, worker, options...)
}
