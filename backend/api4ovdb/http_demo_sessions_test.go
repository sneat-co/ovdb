package api4ovdb

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	corefacade "github.com/sneat-co/sneat-go-core/facade"
)

type fakeDemoSessions struct {
	owner  string
	create facade4ovdb.DemoSessionRequest
	ended  string
}

func (f *fakeDemoSessions) Create(_ context.Context, owner string, request facade4ovdb.DemoSessionRequest) (facade4ovdb.DemoSession, error) {
	f.owner, f.create = owner, request
	return facade4ovdb.DemoSession{SessionID: "session_1", OwnerUserID: owner, SpaceID: "space_1", SpaceType: "group", DatabaseID: "demo-sneat-space", ExpiresAt: time.Date(2026, 9, 2, 13, 0, 0, 0, time.UTC), ProxyURL: "https://data.example", AppURL: "https://listus.app/space/group/space_1/lists", TunnelToken: "secret"}, nil
}
func (f *fakeDemoSessions) Get(_ context.Context, owner, spaceID string) (facade4ovdb.DemoSessionMetadata, error) {
	return facade4ovdb.DemoSessionMetadata{SessionID: "session_1", OwnerUserID: owner, SpaceID: spaceID, SpaceType: "group", DatabaseID: "demo-sneat-space", ExpiresAt: time.Date(2026, 9, 2, 13, 0, 0, 0, time.UTC), ProxyURL: "https://data.example", AppURL: "https://listus.app/space/group/space_1/lists"}, nil
}
func (f *fakeDemoSessions) End(_ context.Context, owner, sessionID string) error {
	f.owner, f.ended = owner, sessionID
	return nil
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
	originalVerify := verifyRequestAndCreateUserContext
	t.Cleanup(func() { verifyRequestAndCreateUserContext = originalVerify })
	verifyRequestAndCreateUserContext = func(_ http.ResponseWriter, r *http.Request, _ verify.RequestOptions) (corefacade.ContextWithUser, error) {
		return corefacade.NewContextWithUserID(r.Context(), "user_1"), nil
	}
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
