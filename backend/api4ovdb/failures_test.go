package api4ovdb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/facade"
)

var errTest = errors.New("private detail")

// serve calls a handler the way the Cloudflare proxy does, with a device token.
func serve(handler http.HandlerFunc, target, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	r.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	r.Header.Set("Authorization", "Bearer device-token")
	r.Header.Set("Content-Type", "application/json")
	if !strings.HasPrefix(body, "{") {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

// deviceRoutes are the endpoints that only the proxy may call, each with a
// request that it accepts.
var deviceRoutes = map[string]struct {
	handler      http.HandlerFunc
	target, body string
}{
	"code":           {httpPostDeviceAuthorizationCode, "/", "client_id=cli"},
	"token":          {httpPostDeviceAuthorizationToken, "/", "client_id=cli&device_code=d&grant_type=" + deviceauth4ovdb.DeviceGrantType},
	"userinfo":       {httpGetDeviceAuthorizationUserInfo, "/", ""},
	"revoke":         {httpPostDeviceAuthorizationRevoke, "/", "token=t"},
	"preview":        {httpGetDeviceAuthorizationPreview, "/", ""},
	"decision":       {httpPostDeviceAuthorizationDecision, "/", `{"user_code":"c","decision":"approve"}`},
	"devices":        {httpGetAuthorizedDevices, "/", ""},
	"devices/revoke": {httpPostRevokeAuthorizedDevice, "/", `{"device_id":"d"}`},
	"databases":      {httpGetCloudDatabases, "/", ""},
	"database":       {httpGetCloudDatabase, "/?id=db", ""},
	"demo create":    {httpPostDemoSession, "/", `{"requestId":"r","app":"listus","localPort":6832,"originToken":"o"}`},
	"demo get":       {httpGetDemoSession, "/?spaceId=s", ""},
	"demo end":       {httpPostEndDemoSession, "/", `{"sessionId":"s"}`},
}

func testDeviceService() *fakeDeviceAuthService {
	return &fakeDeviceAuthService{outcome: deviceauth4ovdb.ExchangeIssued, userInfo: deviceauth4ovdb.UserInfoResponse{
		Subject: "user1", Scope: deviceauth4ovdb.ScopeDatabasesRead + " " + deviceauth4ovdb.ScopeDemoWrite,
	}}
}

func TestDeviceRoutesHideFailures(t *testing.T) {
	setDeviceAuthProxySecret(t)
	mockVerify(t)
	withDatabaseCatalogue(t, new(fakeDatabaseCatalogue), nil)
	withDemoSessions(t, new(fakeDemoSessions))
	for name, route := range deviceRoutes {
		withDeviceAuthService(t, testDeviceService())
		if w := serve(route.handler, route.target, route.body); w.Code != http.StatusOK {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		// Not from the proxy.
		w := httptest.NewRecorder()
		if route.handler(w, httptest.NewRequest(http.MethodPost, route.target, strings.NewReader(route.body))); w.Code != http.StatusUnauthorized {
			t.Errorf("%s without the proxy secret: %d %s", name, w.Code, w.Body)
		}
		failing := testDeviceService()
		failing.err = errTest
		withDeviceAuthService(t, failing)
		failed := serve(route.handler, route.target, route.body)
		newDeviceAuthService = func(context.Context) (deviceAuthService, error) { return nil, errTest }
		for what, w := range map[string]*httptest.ResponseRecorder{"failed": failed, "not configured": serve(route.handler, route.target, route.body)} {
			if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), errTest.Error()) {
				t.Errorf("%s %s: %d %s", name, what, w.Code, w.Body)
			}
		}
	}
}

func TestDeviceServiceErrorsHaveTheirOwnStatus(t *testing.T) {
	setDeviceAuthProxySecret(t)
	mockVerify(t)
	for _, tc := range []struct {
		route  string
		err    error
		status int
		body   string
	}{
		{"code", deviceauth4ovdb.ErrInvalidClient, 401, "invalid_client"},
		{"code", deviceauth4ovdb.ErrInvalidScope, 400, "invalid_scope"},
		{"code", deviceauth4ovdb.ErrInvalidDeviceInfo, 400, "invalid_request"},
		{"token", deviceauth4ovdb.ErrInvalidClient, 401, "invalid_client"},
		{"userinfo", deviceauth4ovdb.ErrInvalidToken, 401, "invalid_token"},
		{"demo get", deviceauth4ovdb.ErrInvalidToken, 401, "invalid_token"},
		{"preview", deviceauth4ovdb.ErrAuthorizationNotFound, 404, "not valid"},
		{"preview", deviceauth4ovdb.ErrAuthorizationExpired, 410, "expired"},
		{"preview", deviceauth4ovdb.ErrAuthorizationDecided, 409, "already been used"},
		{"decision", deviceauth4ovdb.ErrAuthorizationNotFound, 404, "not valid"},
		{"decision", deviceauth4ovdb.ErrAuthorizationExpired, 409, "already decided"},
		{"decision", deviceauth4ovdb.ErrAuthorizationDecided, 409, "already decided"},
		{"devices/revoke", deviceauth4ovdb.ErrAuthorizedDeviceNotFound, 404, "not found"},
	} {
		service := testDeviceService()
		service.err = tc.err
		withDeviceAuthService(t, service)
		route := deviceRoutes[tc.route]
		if w := serve(route.handler, route.target, route.body); w.Code != tc.status || !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s, %v: %d %s", tc.route, tc.err, w.Code, w.Body)
		}
	}
	for outcome, code := range map[deviceauth4ovdb.ExchangeOutcome]string{
		deviceauth4ovdb.ExchangeSlowDown: "slow_down",
		deviceauth4ovdb.ExchangeDenied:   "access_denied",
		deviceauth4ovdb.ExchangeExpired:  "expired_token",
		deviceauth4ovdb.ExchangeInvalid:  "expired_token",
		"consumed before":                "invalid_grant",
	} {
		service := testDeviceService()
		service.outcome = outcome
		withDeviceAuthService(t, service)
		route := deviceRoutes["token"]
		if w := serve(route.handler, route.target, route.body); w.Code != 400 || !strings.Contains(w.Body.String(), `"`+code+`"`) {
			t.Errorf("exchange %v: %d %s", outcome, w.Code, w.Body)
		}
	}
}

func TestMalformedDeviceRequests(t *testing.T) {
	setDeviceAuthProxySecret(t)
	mockVerify(t)
	withDeviceAuthService(t, testDeviceService())
	withDatabaseCatalogue(t, new(fakeDatabaseCatalogue), nil)
	withDemoSessions(t, new(fakeDemoSessions))
	for _, tc := range []struct{ route, target, body, want string }{
		{"code", "/", "client_id=%zz", "not valid form data"},
		{"code", "/", "scope=x", "client_id is required"},
		{"token", "/", "client_id=%zz", "not valid form data"},
		{"token", "/", "grant_type=password", "unsupported_grant_type"},
		{"token", "/", "client_id=cli&grant_type=" + deviceauth4ovdb.DeviceGrantType, "device_code are required"},
		{"revoke", "/", "token=%zz", "not valid form data"},
		{"database", "/?id=%20", "", "id is required"},
		{"databases", "/?pageSize=x", "", "from 1 to 100"},
		{"databases", "/?pageSize=101", "", "from 1 to 100"},
		{"databases", "/?pageSize=0", "", "from 1 to 100"},
		{"demo get", "/", "", "spaceId is required"},
	} {
		if w := serve(deviceRoutes[tc.route].handler, tc.target, tc.body); w.Code != 400 || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s %s %s: %d %s", tc.route, tc.target, tc.body, w.Code, w.Body)
		}
	}
	for _, valid := range []interface{ Validate() error }{
		authorizedDeviceRevocationRequest{DeviceID: "d"},
		deviceAuthorizationDecisionRequest{UserCode: "c", Decision: deviceauth4ovdb.DecisionDeny},
	} {
		if err := valid.Validate(); err != nil {
			t.Errorf("%+v: %v", valid, err)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	w := httptest.NewRecorder()
	if httpGetCloudDatabases(w, r); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "bearer token is required") {
		t.Errorf("without a token: %d %s", w.Code, w.Body)
	}
}

// The token of the Authorization header is revoked if the form names none.
func TestRevokeTheTokenOfTheRequest(t *testing.T) {
	setDeviceAuthProxySecret(t)
	service := testDeviceService()
	withDeviceAuthService(t, service)
	if w := serve(httpPostDeviceAuthorizationRevoke, "/", "a=b"); w.Code != http.StatusOK || service.revokedToken != "device-token" {
		t.Errorf("%d, revoked %q", w.Code, service.revokedToken)
	}
}

func TestCatalogueAndDemoFailures(t *testing.T) {
	setDeviceAuthProxySecret(t)
	withDeviceAuthService(t, testDeviceService())
	check := func(route string, status int, code string) {
		t.Helper()
		if w := serve(deviceRoutes[route].handler, deviceRoutes[route].target, deviceRoutes[route].body); w.Code != status || !strings.Contains(w.Body.String(), code) || strings.Contains(w.Body.String(), errTest.Error()) {
			t.Errorf("%s: %d %s", route, w.Code, w.Body)
		}
	}
	withDatabaseCatalogue(t, nil, errTest)
	check("databases", 503, "temporarily_unavailable")
	withDatabaseCatalogue(t, &fakeDatabaseCatalogue{err: errTest}, nil)
	check("databases", 503, "temporarily_unavailable")
	check("database", 503, "temporarily_unavailable")
	withDatabaseCatalogue(t, &fakeDatabaseCatalogue{err: facade4ovdb.ErrDatabaseCatalogueInvalidRequest}, nil)
	check("databases", 400, "invalid_request")

	withDemoSessions(t, nil)
	newDemoSessions = func(context.Context) (facade4ovdb.DemoSessions, error) { return nil, errTest }
	check("demo get", 503, "Demo sessions are disabled")
	check("demo end", 503, "Demo sessions are disabled")
}

// A handler stops when the request is not verified: the verifier has written the
// response.
func TestUnverifiedRequestsStop(t *testing.T) {
	setDeviceAuthProxySecret(t)
	mockVerify(t)
	reject := func(w http.ResponseWriter) (facade.ContextWithUser, error) {
		w.WriteHeader(http.StatusTeapot)
		return nil, errTest
	}
	verifyAuthenticatedRequestAndDecodeBody = func(w http.ResponseWriter, _ *http.Request, _ verify.RequestOptions, _ facade.Request) (facade.ContextWithUser, error) {
		return reject(w)
	}
	verifyRequestAndCreateUserContext = func(w http.ResponseWriter, _ *http.Request, _ verify.RequestOptions) (facade.ContextWithUser, error) {
		return reject(w)
	}
	for name, handler := range map[string]http.HandlerFunc{
		"devices": httpGetAuthorizedDevices, "revoke device": httpPostRevokeAuthorizedDevice, "decision": httpPostDeviceAuthorizationDecision,
		"browser session": httpGetDemoSessionBrowser, "set credentials": httpPostSetUserCredentials, "delete credentials": httpPostDeleteUserCredentials,
		"get grant": httpGetServerGrant, "set grant": httpPostSetServerGrant,
	} {
		if w := serve(handler, "/", "{}"); w.Code != http.StatusTeapot || w.Body.Len() != 0 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

func TestUnencodableResponse(t *testing.T) {
	w := httptest.NewRecorder()
	if writeDeviceAuthJSON(w, http.StatusOK, make(chan int)); w.Code != http.StatusInternalServerError {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	assertNoStore(t, w)
}

type failingWritableSandbox struct{ facade4ovdb.WritableSandbox }

func (failingWritableSandbox) Create(context.Context, string, string) (info facade4ovdb.WritableSandboxInfo, err error) {
	return info, errTest
}

func (failingWritableSandbox) Get(context.Context, string) (info facade4ovdb.WritableSandboxInfo, err error) {
	return info, errTest
}

func (failingWritableSandbox) Delete(context.Context, string) error { return errTest }

func (failingWritableSandbox) Execute(context.Context, string, string, string, []any) (response sandbox4ovdb.QueryResponse, err error) {
	return response, errTest
}

func TestSandboxFailuresAreHidden(t *testing.T) {
	withWritableSandbox(t, failingWritableSandbox{})
	for _, route := range sandboxHandlers {
		w := serve(route.handler, "/", `{"requestId":"r","database":"chinook","sql":"SELECT 1"}`)
		if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), errTest.Error()) {
			t.Errorf("%s: %d %s", route.name, w.Code, w.Body)
		}
	}
}

func TestSandboxIsDisabledByDefault(t *testing.T) {
	t.Setenv("OVDB_SANDBOX_ENABLED", "")
	if sandbox, err := newWritableSandbox(t.Context()); err == nil {
		t.Errorf("opened %v", sandbox)
	}
}

func TestAnonymousProviderIsFoundInAnyTokenShape(t *testing.T) {
	type firebase struct{ SignInProvider string }
	type pointer struct{ Firebase *firebase }
	type dynamic struct{ Firebase any }
	anonymous := &firebase{"anonymous"}
	for name, tc := range map[string]struct {
		token any
		want  bool
	}{
		"pointers":        {&pointer{anonymous}, true},
		"interface":       {dynamic{anonymous}, true},
		"another":         {&pointer{&firebase{"password"}}, false},
		"nil":             {nil, false},
		"nil token":       {(*pointer)(nil), false},
		"nil claims":      {pointer{}, false},
		"no claims":       {struct{}{}, false},
		"not a struct":    {"anonymous", false},
		"claims a string": {dynamic{"anonymous"}, false},
	} {
		if got := hasAnonymousFirebaseProvider(tc.token); got != tc.want {
			t.Errorf("%s = %v", name, got)
		}
	}
}
