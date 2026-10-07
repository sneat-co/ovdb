package api4ovdb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/sneatauth"
)

var sandboxHandlers = []struct {
	name    string
	handler http.HandlerFunc
}{
	{"create", httpPostWritableSandbox}, {"get", httpGetWritableSandbox},
	{"delete", httpDeleteWritableSandbox}, {"query", httpPostWritableSandboxQuery},
}

func TestWritableSandboxHandlersStopBeforeProviderOnInvalidIdentity(t *testing.T) {
	for _, identity := range []string{"verification failed", "missing token", "mismatched subject", "anonymous"} {
		for _, route := range sandboxHandlers {
			t.Run(identity+"/"+route.name, func(t *testing.T) {
				withWritableSandbox(t, nil)
				factoryCalled := false
				newWritableSandbox = func(context.Context) (facade4ovdb.WritableSandbox, error) {
					factoryCalled = true
					return nil, errors.New("must not provision")
				}
				want := http.StatusUnauthorized
				if identity == "anonymous" {
					want = http.StatusForbidden
				}
				verifyRequestAndCreateUserContext = func(w http.ResponseWriter, r *http.Request, _ verify.RequestOptions) (facade.ContextWithUser, error) {
					if identity == "verification failed" {
						w.WriteHeader(http.StatusUnauthorized)
						return nil, errors.New("bad signature")
					}
					if identity == "missing token" {
						return facade.NewContextWithUserID(r.Context(), "user-a"), nil
					}
					provider, uid := "password", "user-b"
					if identity == "anonymous" {
						provider, uid = "anonymous", "user-a"
					}
					ctx := sneatauth.NewContextWithAuthToken(r.Context(), &sneatauth.Token{UID: uid, Original: firebaseIdentity(provider)})
					return facade.NewContextWithUserID(ctx, "user-a"), nil
				}
				response := httptest.NewRecorder()
				route.handler(response, httptest.NewRequest(http.MethodPost, "/v0/ovdb/sandbox", strings.NewReader(`{"requestId":"req_1","database":"chinook","sql":"SELECT 1"}`)))
				if response.Code != want || factoryCalled {
					t.Fatalf("status=%d providerCalled=%v, want=%d", response.Code, factoryCalled, want)
				}
			})
		}
	}
}

func TestWritableSandboxHandlersHideConfigurationErrors(t *testing.T) {
	for _, route := range sandboxHandlers {
		t.Run(route.name, func(t *testing.T) {
			withWritableSandbox(t, nil)
			newWritableSandbox = func(context.Context) (facade4ovdb.WritableSandbox, error) {
				return nil, errors.New("private-provider-key")
			}
			response := httptest.NewRecorder()
			route.handler(response, httptest.NewRequest(http.MethodPost, "/v0/ovdb/sandbox", strings.NewReader(`{"requestId":"req_1","database":"chinook","sql":"SELECT 1"}`)))
			if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "private-provider-key") {
				t.Fatalf("unexpected response: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestWritableSandboxRejectsMalformedRequestsBeforeProvisioning(t *testing.T) {
	for _, body := range []string{`{`, `{}`, `{"requestId":"../bad"}`, `{"requestId":"` + strings.Repeat("a", maxWritableSandboxRequestBytes) + `"}`} {
		withWritableSandbox(t, nil)
		response := httptest.NewRecorder()
		httpPostWritableSandbox(response, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("malformed create status=%d", response.Code)
		}
	}
	for _, body := range []string{`{`, `{}`, `{"database":"chinook","sql":" "}`, `{"database":"chinook","sql":"SELECT $1","args":[{}]}`, `{"database":"chinook","sql":"SELECT $1","args":[[]]}`, `{"database":"chinook","sql":"SELECT 1","args":[` + strings.Repeat("0,", 100) + `0]}`} {
		withWritableSandbox(t, nil)
		response := httptest.NewRecorder()
		httpPostWritableSandboxQuery(response, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("malformed SQL status=%d", response.Code)
		}
	}
}

func TestWritableSandboxScalarArgumentsAndOwnerOnReadDelete(t *testing.T) {
	f := new(fakeWritableSandbox)
	withWritableSandbox(t, f)
	response := httptest.NewRecorder()
	httpPostWritableSandboxQuery(response, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"database":"chinook","sql":"SELECT $1,$2,$3,$4","args":["quoted",true,null,1.234567890123456789]}`)))
	if response.Code != http.StatusOK || len(f.args) != 4 || f.args[0] != "quoted" || f.args[1] != true || f.args[2] != nil || f.args[3] != "1.234567890123456789" {
		t.Fatalf("status=%d args=%#v", response.Code, f.args)
	}
	for _, handler := range []http.HandlerFunc{httpGetWritableSandbox, httpDeleteWritableSandbox} {
		f.owner = ""
		response = httptest.NewRecorder()
		handler(response, httptest.NewRequest(http.MethodGet, "/?owner=attacker", nil))
		if response.Code != http.StatusOK || f.owner != "verified_user" {
			t.Fatalf("status=%d owner=%s", response.Code, f.owner)
		}
	}
}

func TestWritableSandboxServiceErrorsMapWithoutLeakingInternalDetails(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		retry  string
	}{
		{sandbox4ovdb.ErrUnsupportedSandboxSQL, 400, ""}, {facade4ovdb.ErrRegisteredSandboxUserRequired, 403, ""},
		{sandbox4ovdb.ErrSandboxBusy, 409, "30"}, {sandbox4ovdb.ErrSandboxExists, 409, "30"}, {sandbox4ovdb.ErrSandboxGone, 404, ""},
		{errors.New("query result exceeds the limit"), 400, ""}, {errors.New("growth threshold reached"), 400, ""},
		{errors.New("database is not part of this branch"), 400, ""}, {errors.New("private-provider-key"), 503, ""},
	} {
		response := httptest.NewRecorder()
		writeSandboxServiceError(response, tc.err)
		if response.Code != tc.status || response.Header().Get("Retry-After") != tc.retry || strings.Contains(response.Body.String(), "private-provider-key") {
			t.Fatalf("error=%v status=%d retry=%q body=%s", tc.err, response.Code, response.Header().Get("Retry-After"), response.Body.String())
		}
	}
}

func TestWritableSandboxEnvironmentIncludesDedicatedWriterSecret(t *testing.T) {
	values := map[string]string{"OVDB_SANDBOX_ENABLED": "TRUE", "OVDB_SANDBOX_NEON_API_KEY": "test-api", "OVDB_SANDBOX_NEON_PROJECT_ID": "project-test", "OVDB_SANDBOX_NEON_SOURCE_BRANCH_ID": "branch-test", "OVDB_SANDBOX_NEON_ADMIN_ROLE": "owner", "OVDB_SANDBOX_NEON_WRITER_PASSWORD_KEY": "dedicated-writer-secret"}
	for k, v := range values {
		t.Setenv(k, v)
	}
	c := writableSandboxConfigFromEnvironment()
	if !c.Enabled || c.NeonAPIKey != "test-api" || c.NeonProjectID != "project-test" || c.NeonSourceBranchID != "branch-test" || c.NeonAdminRole != "owner" || c.NeonWriterPasswordKey != "dedicated-writer-secret" {
		t.Fatalf("config=%+v", c)
	}
}
