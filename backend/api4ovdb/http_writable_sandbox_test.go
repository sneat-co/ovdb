package api4ovdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/sneatauth"
)

type firebaseIdentityFixture struct {
	Firebase struct{ SignInProvider string }
}

func firebaseIdentity(provider string) firebaseIdentityFixture {
	var token firebaseIdentityFixture
	token.Firebase.SignInProvider = provider
	return token
}

type fakeWritableSandbox struct {
	owner, requestID, database, sql string
	args                            []any
	queryResult                     sandbox4ovdb.QueryResponse
}

func (f *fakeWritableSandbox) Create(_ context.Context, owner, requestID string) (facade4ovdb.WritableSandboxInfo, error) {
	f.owner, f.requestID = owner, requestID
	return facade4ovdb.WritableSandboxInfo{Databases: []string{"chinook"}, IdleExpiresAt: time.Now().Add(7 * 24 * time.Hour)}, nil
}
func (f *fakeWritableSandbox) Get(_ context.Context, owner string) (facade4ovdb.WritableSandboxInfo, error) {
	f.owner = owner
	return facade4ovdb.WritableSandboxInfo{}, nil
}
func (f *fakeWritableSandbox) Delete(_ context.Context, owner string) error {
	f.owner = owner
	return nil
}
func (f *fakeWritableSandbox) Execute(_ context.Context, owner, database, query string, args []any) (sandbox4ovdb.QueryResponse, error) {
	f.owner, f.database, f.sql, f.args = owner, database, query, args
	return f.queryResult, nil
}
func (f *fakeWritableSandbox) SweepExpired(context.Context, int) error { return nil }

func withWritableSandbox(t *testing.T, f facade4ovdb.WritableSandbox) {
	t.Helper()
	oldFactory, oldVerify := newWritableSandbox, verifyRequestAndCreateUserContext
	newWritableSandbox = func(context.Context) (facade4ovdb.WritableSandbox, error) { return f, nil }
	verifyRequestAndCreateUserContext = func(_ http.ResponseWriter, r *http.Request, _ verify.RequestOptions) (facade.ContextWithUser, error) {
		ctx := sneatauth.NewContextWithAuthToken(r.Context(), &sneatauth.Token{UID: "verified_user", Original: firebaseIdentity("password")})
		return facade.NewContextWithUserID(ctx, "verified_user"), nil
	}
	t.Cleanup(func() { newWritableSandbox = oldFactory; verifyRequestAndCreateUserContext = oldVerify })
}

func TestWritableSandboxRoutesRejectFirebaseAnonymousIdentity(t *testing.T) {
	oldFactory, oldVerify := newWritableSandbox, verifyRequestAndCreateUserContext
	called := false
	newWritableSandbox = func(context.Context) (facade4ovdb.WritableSandbox, error) {
		called = true
		return nil, nil
	}
	verifyRequestAndCreateUserContext = func(_ http.ResponseWriter, r *http.Request, _ verify.RequestOptions) (facade.ContextWithUser, error) {
		ctx := sneatauth.NewContextWithAuthToken(r.Context(), &sneatauth.Token{UID: "anonymous_user", Original: firebaseIdentity("anonymous")})
		return facade.NewContextWithUserID(ctx, "anonymous_user"), nil
	}
	t.Cleanup(func() { newWritableSandbox = oldFactory; verifyRequestAndCreateUserContext = oldVerify })
	req := httptest.NewRequest(http.MethodGet, "/v0/ovdb/sandbox", nil)
	rec := httptest.NewRecorder()
	httpGetWritableSandbox(rec, req)
	if rec.Code != http.StatusForbidden || called {
		t.Fatalf("anonymous request code=%d serviceCalled=%v body=%s", rec.Code, called, rec.Body.String())
	}
}

func TestWritableSandboxRoutesUseVerifiedOwnerAndHideProviderResources(t *testing.T) {
	f := new(fakeWritableSandbox)
	withWritableSandbox(t, f)
	req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/sandbox", strings.NewReader(`{"requestId":"req_1","ownerUserId":"attacker"}`))
	rec := httptest.NewRecorder()
	httpPostWritableSandbox(rec, req)
	if rec.Code != http.StatusOK || f.owner != "verified_user" || f.requestID != "req_1" {
		t.Fatalf("create code=%d fake=%+v body=%s", rec.Code, f, rec.Body.String())
	}
	for _, secret := range []string{"ProjectID", "BranchID", "EndpointID", "password"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("response leaked %s: %s", secret, rec.Body.String())
		}
	}
}

func TestWritableSandboxQueryPreservesWideJSONIntegersAndTypedResults(t *testing.T) {
	f := &fakeWritableSandbox{queryResult: sandbox4ovdb.QueryResponse{Columns: []sandbox4ovdb.QueryColumn{{Name: "id", TypeOID: 20}}, Rows: [][]any{{"9223372036854775807"}}}}
	withWritableSandbox(t, f)
	req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/sandbox/query", strings.NewReader(`{"database":"chinook","sql":"SELECT $1::bigint","args":[9223372036854775807]}`))
	rec := httptest.NewRecorder()
	httpPostWritableSandboxQuery(rec, req)
	if rec.Code != http.StatusOK || f.owner != "verified_user" || f.args[0] != "9223372036854775807" {
		t.Fatalf("query code=%d args=%#v body=%s", rec.Code, f.args, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	columns := body["columns"].([]any)
	if columns[0].(map[string]any)["typeOid"] != float64(20) {
		t.Fatalf("column type metadata=%v", columns)
	}
}
