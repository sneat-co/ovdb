package api4ovdb

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/demo4ovdb"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	corefacade "github.com/sneat-co/sneat-go-core/facade"
)

type fakeDemoSessions struct {
	owner, getOwner, allowedOwner string
	create                        facade4ovdb.DemoSessionRequest
	ended                         string
	createErr                     error
	endErr                        error
}

func (f *fakeDemoSessions) Create(_ context.Context, owner string, request facade4ovdb.DemoSessionRequest) (facade4ovdb.DemoSession, error) {
	f.owner, f.create = owner, request
	if f.createErr != nil {
		return facade4ovdb.DemoSession{}, f.createErr
	}
	return facade4ovdb.DemoSession{SessionID: "session_1", OwnerUserID: owner, SpaceID: "space_1", SpaceType: "group", DatabaseID: "demo-sneat-space", ExpiresAt: time.Date(2026, 9, 2, 13, 0, 0, 0, time.UTC), ProxyURL: "https://data.example", AppURL: "https://listus.app/space/group/space_1/lists", TunnelToken: "secret"}, nil
}

func TestDemoSessionHTTPMapsLifecycleContentionToRetryable429(t *testing.T) {
	setDeviceAuthProxySecret(t)
	service := &fakeDeviceAuthService{userInfo: deviceauth4ovdb.UserInfoResponse{Subject: "user_1", Scope: deviceauth4ovdb.ScopeDemoWrite}}
	withDeviceAuthService(t, service)
	withDemoSessions(t, &fakeDemoSessions{createErr: demo4ovdb.ErrRateLimited})
	request := httptest.NewRequest(http.MethodPost, "/v0/ovdb/demo/sessions", bytes.NewBufferString(`{"requestId":"request_1","app":"listus","localPort":6832,"originToken":"origin-secret"}`))
	request.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	request.Header.Set("Authorization", "Bearer device-token")
	recorder := httptest.NewRecorder()
	httpPostDemoSession(recorder, request)
	if recorder.Code != http.StatusTooManyRequests || recorder.Header().Get("Retry-After") != "60" || !strings.Contains(recorder.Body.String(), "slow_down") {
		t.Fatalf("response=%d headers=%v body=%s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
}
func (f *fakeDemoSessions) Get(_ context.Context, owner, spaceID string) (facade4ovdb.DemoSessionMetadata, error) {
	f.getOwner = owner
	if f.allowedOwner != "" && owner != f.allowedOwner {
		return facade4ovdb.DemoSessionMetadata{}, errors.New("session belongs to another owner")
	}
	return facade4ovdb.DemoSessionMetadata{SessionID: "session_1", OwnerUserID: owner, SpaceID: spaceID, SpaceType: "group", DatabaseID: "demo-sneat-space", ExpiresAt: time.Date(2026, 9, 2, 13, 0, 0, 0, time.UTC), ProxyURL: "https://data.example", AppURL: "https://listus.app/space/group/space_1/lists"}, nil
}
func (f *fakeDemoSessions) End(_ context.Context, owner, sessionID string) error {
	f.owner, f.ended = owner, sessionID
	return f.endErr
}

func withDemoSessions(t *testing.T, controller facade4ovdb.DemoSessions) {
	t.Helper()
	original := newDemoSessions
	t.Cleanup(func() { newDemoSessions = original })
	newDemoSessions = func(context.Context) (facade4ovdb.DemoSessions, error) { return controller, nil }
}

func TestDemoSessionHTTPRequiresScopeAndKeepsSecretsOutOfMetadata(t *testing.T) {
	setDeviceAuthProxySecret(t)
	service := &fakeDeviceAuthService{userInfo: deviceauth4ovdb.UserInfoResponse{Subject: "user_1", Scope: deviceauth4ovdb.ScopeDemoWrite}}
	withDeviceAuthService(t, service)
	controller := new(fakeDemoSessions)
	withDemoSessions(t, controller)
	body := bytes.NewBufferString(`{"requestId":"request_1","app":"listus","localPort":6832,"originToken":"origin-secret"}`)
	request := httptest.NewRequest(http.MethodPost, "/v0/ovdb/demo/sessions", body)
	request.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	request.Header.Set("Authorization", "Bearer device-token")
	recorder := httptest.NewRecorder()
	httpPostDemoSession(recorder, request)
	if recorder.Code != http.StatusOK || controller.owner != "user_1" || controller.create.OriginToken != "origin-secret" || !strings.Contains(recorder.Body.String(), "tunnelToken") || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("response=%d %s controller=%+v headers=%v", recorder.Code, recorder.Body.String(), controller, recorder.Header())
	}
	metadataRequest := httptest.NewRequest(http.MethodGet, "/v0/ovdb/demo/session?spaceId=space_1", nil)
	metadataRequest.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	metadataRequest.Header.Set("Authorization", "Bearer device-token")
	metadataRecorder := httptest.NewRecorder()
	httpGetDemoSession(metadataRecorder, metadataRequest)
	if metadataRecorder.Code != http.StatusOK || strings.Contains(metadataRecorder.Body.String(), "Token") || strings.Contains(metadataRecorder.Body.String(), "origin") {
		t.Fatalf("metadata=%d %s", metadataRecorder.Code, metadataRecorder.Body.String())
	}
	service.userInfo.Scope = deviceauth4ovdb.ScopeAccountRead
	forbidden := httptest.NewRecorder()
	httpPostDemoSession(forbidden, request)
	if forbidden.Code != http.StatusForbidden || !strings.Contains(forbidden.Body.String(), "demo:write") {
		t.Fatalf("forbidden=%d %s", forbidden.Code, forbidden.Body.String())
	}
}

func TestDemoSessionMetadataSeparatesDeviceAndBrowserIdentity(t *testing.T) {
	controller := &fakeDemoSessions{allowedOwner: "user_1"}
	withDemoSessions(t, controller)
	originalVerify := verifyRequestAndCreateUserContext
	verified := 0
	verifyRequestAndCreateUserContext = func(_ http.ResponseWriter, r *http.Request, _ verify.RequestOptions) (corefacade.ContextWithUser, error) {
		verified++
		return corefacade.NewContextWithUserID(r.Context(), "user_1"), nil
	}
	t.Cleanup(func() { verifyRequestAndCreateUserContext = originalVerify })

	// The canonical device SDK path must not fall back to browser Firebase auth.
	deviceWithoutProxy := httptest.NewRecorder()
	httpGetDemoSession(deviceWithoutProxy, httptest.NewRequest(http.MethodGet, "/v0/ovdb/demo/session?spaceId=space_1", nil))
	if deviceWithoutProxy.Code != http.StatusServiceUnavailable || verified != 0 {
		t.Fatalf("device path code=%d firebase-verifications=%d", deviceWithoutProxy.Code, verified)
	}

	// The browser relay has no device-auth header and resolves the Firebase owner.
	browser := httptest.NewRecorder()
	httpGetDemoSessionBrowser(browser, httptest.NewRequest(http.MethodGet, "/v0/ovdb/demo/session/browser?spaceId=space_1", nil))
	if browser.Code != http.StatusOK || controller.getOwner != "user_1" || verified != 1 {
		t.Fatalf("browser code=%d owner=%q firebase-verifications=%d", browser.Code, controller.getOwner, verified)
	}

	// A verified but different browser user cannot retrieve the owner session.
	verifyRequestAndCreateUserContext = func(_ http.ResponseWriter, r *http.Request, _ verify.RequestOptions) (corefacade.ContextWithUser, error) {
		return corefacade.NewContextWithUserID(r.Context(), "user_2"), nil
	}
	wrongOwner := httptest.NewRecorder()
	httpGetDemoSessionBrowser(wrongOwner, httptest.NewRequest(http.MethodGet, "/v0/ovdb/demo/session/browser?spaceId=space_1", nil))
	if wrongOwner.Code != http.StatusNotFound || controller.getOwner != "user_2" {
		t.Fatalf("wrong owner code=%d owner=%q", wrongOwner.Code, controller.getOwner)
	}
}

func TestEndDemoSessionHTTPAuthenticatesValidatesAndPreservesOwnership(t *testing.T) {
	setDeviceAuthProxySecret(t)
	service := &fakeDeviceAuthService{userInfo: deviceauth4ovdb.UserInfoResponse{Subject: "user_1", Scope: deviceauth4ovdb.ScopeDemoWrite}}
	withDeviceAuthService(t, service)
	controller := new(fakeDemoSessions)
	withDemoSessions(t, controller)

	request := httptest.NewRequest(http.MethodPost, "/v0/ovdb/demo/session/end", bytes.NewBufferString(`{"sessionId":"session_1"}`))
	request.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	request.Header.Set("Authorization", "Bearer device-token")
	recorder := httptest.NewRecorder()
	httpPostEndDemoSession(recorder, request)
	if recorder.Code != http.StatusOK || controller.owner != "user_1" || controller.ended != "session_1" {
		t.Fatalf("end response=%d controller=%+v", recorder.Code, controller)
	}

	invalid := httptest.NewRequest(http.MethodPost, "/v0/ovdb/demo/session/end", bytes.NewBufferString(`{"sessionId":"bad id"}`))
	invalid.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	invalid.Header.Set("Authorization", "Bearer device-token")
	invalidRecorder := httptest.NewRecorder()
	httpPostEndDemoSession(invalidRecorder, invalid)
	if invalidRecorder.Code != http.StatusBadRequest || controller.ended != "session_1" {
		t.Fatalf("invalid end response=%d controller=%+v", invalidRecorder.Code, controller)
	}

	controller.endErr = errors.New("other owner's session")
	missing := httptest.NewRequest(http.MethodPost, "/v0/ovdb/demo/session/end", bytes.NewBufferString(`{"sessionId":"session_2"}`))
	missing.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	missing.Header.Set("Authorization", "Bearer device-token")
	missingRecorder := httptest.NewRecorder()
	httpPostEndDemoSession(missingRecorder, missing)
	if missingRecorder.Code != http.StatusNotFound || controller.owner != "user_1" || controller.ended != "session_2" {
		t.Fatalf("wrong-owner end response=%d controller=%+v", missingRecorder.Code, controller)
	}
}

func TestDemoSessionHTTPRejectsInvalidRequestsAndMapsUnavailable(t *testing.T) {
	setDeviceAuthProxySecret(t)
	service := &fakeDeviceAuthService{userInfo: deviceauth4ovdb.UserInfoResponse{Subject: "user_1", Scope: deviceauth4ovdb.ScopeDemoWrite}}
	withDeviceAuthService(t, service)
	request := func(body string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v0/ovdb/demo/session", bytes.NewBufferString(body))
		r.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
		r.Header.Set("Authorization", "Bearer device-token")
		return r
	}

	invalid := httptest.NewRecorder()
	httpPostDemoSession(invalid, request(`{"requestId":"bad id","app":"listus","localPort":0}`))
	if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), "invalid_request") {
		t.Fatalf("invalid create=%d %s", invalid.Code, invalid.Body.String())
	}

	original := newDemoSessions
	t.Cleanup(func() { newDemoSessions = original })
	newDemoSessions = func(context.Context) (facade4ovdb.DemoSessions, error) { return nil, errors.New("disabled") }
	disabled := httptest.NewRecorder()
	httpPostDemoSession(disabled, request(`{"requestId":"request_1","app":"listus","localPort":6832,"originToken":"origin"}`))
	if disabled.Code != http.StatusServiceUnavailable || !strings.Contains(disabled.Body.String(), "temporarily_unavailable") {
		t.Fatalf("disabled create=%d %s", disabled.Code, disabled.Body.String())
	}

	for _, createErr := range []error{demo4ovdb.ErrCapacity, demo4ovdb.ErrDisabled, errors.New("provision failed")} {
		controller := &fakeDemoSessions{createErr: createErr}
		newDemoSessions = func(context.Context) (facade4ovdb.DemoSessions, error) { return controller, nil }
		response := httptest.NewRecorder()
		httpPostDemoSession(response, request(`{"requestId":"request_1","app":"listus","localPort":6832,"originToken":"origin"}`))
		if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "temporarily_unavailable") {
			t.Fatalf("create error %v response=%d %s", createErr, response.Code, response.Body.String())
		}
	}
}

func TestDemoSessionIDValidation(t *testing.T) {
	for value, want := range map[string]bool{"space_1": true, "Session-9": true, "": false, "space id": false, "space/1": false} {
		if got := safeDemoID(value); got != want {
			t.Errorf("safeDemoID(%q)=%t, want %t", value, got, want)
		}
	}
}
