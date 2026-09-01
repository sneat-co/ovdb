// Copyright 2026 Sneat
package api4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/facade"
)

type fakeDeviceAuthService struct {
	startResponse   deviceauth4ovdb.StartResponse
	previewResponse deviceauth4ovdb.PreviewResponse
	tokenResponse   deviceauth4ovdb.TokenResponse
	userInfo        deviceauth4ovdb.UserInfoResponse
	outcome         deviceauth4ovdb.ExchangeOutcome
	err             error
	decisionUserID  string
	revokedToken    string
	startDevice     deviceauth4ovdb.DeviceInfo
	listUserID      string
	revokedDeviceID string
}

func (f *fakeDeviceAuthService) Start(_ context.Context, _ string, _ []string, device deviceauth4ovdb.DeviceInfo) (deviceauth4ovdb.StartResponse, error) {
	f.startDevice = device
	return f.startResponse, f.err
}
func (f *fakeDeviceAuthService) Preview(context.Context, string) (deviceauth4ovdb.PreviewResponse, error) {
	return f.previewResponse, f.err
}
func (f *fakeDeviceAuthService) Decide(_ context.Context, _ string, userID string, _ deviceauth4ovdb.Decision) error {
	f.decisionUserID = userID
	return f.err
}
func (f *fakeDeviceAuthService) Exchange(context.Context, string, string) (deviceauth4ovdb.TokenResponse, deviceauth4ovdb.ExchangeOutcome, error) {
	return f.tokenResponse, f.outcome, f.err
}
func (f *fakeDeviceAuthService) Authenticate(context.Context, string) (deviceauth4ovdb.UserInfoResponse, error) {
	return f.userInfo, f.err
}
func (f *fakeDeviceAuthService) Revoke(_ context.Context, token string) error {
	f.revokedToken = token
	return f.err
}
func (f *fakeDeviceAuthService) ListAuthorizedDevices(_ context.Context, userID string) (deviceauth4ovdb.AuthorizedDevicesResponse, error) {
	f.listUserID = userID
	return deviceauth4ovdb.AuthorizedDevicesResponse{}, f.err
}
func (f *fakeDeviceAuthService) RevokeAuthorizedDevice(_ context.Context, userID, deviceID string) error {
	f.listUserID = userID
	f.revokedDeviceID = deviceID
	return f.err
}

func TestDeviceAuthHTTPJourney(t *testing.T) {
	setDeviceAuthProxySecret(t)
	expiresAt := time.Date(2027, 8, 31, 12, 0, 0, 0, time.UTC)
	service := &fakeDeviceAuthService{
		startResponse: deviceauth4ovdb.StartResponse{
			DeviceCode: "device-secret", UserCode: "BCDF-GHJK", VerificationURI: "https://cloud.openvaultdb.com/device",
			VerificationURIComplete: "https://cloud.openvaultdb.com/device?user_code=BCDF-GHJK", ExpiresIn: 600, Interval: 5,
		},
		tokenResponse: deviceauth4ovdb.TokenResponse{AccessToken: "ovdb_token", TokenType: "Bearer", ExpiresIn: 31_536_000, Scope: deviceauth4ovdb.ScopeAccountRead},
		userInfo:      deviceauth4ovdb.UserInfoResponse{Subject: "user-1", ClientID: deviceauth4ovdb.ClientIDOvdbCLI, Scope: deviceauth4ovdb.ScopeAccountRead, ExpiresAt: expiresAt},
		outcome:       deviceauth4ovdb.ExchangeIssued,
	}
	service.previewResponse.UserCode = "BCDF-GHJK"
	service.previewResponse.Client.ID = deviceauth4ovdb.ClientIDOvdbCLI
	service.previewResponse.Client.Name = "OpenVaultDB CLI"
	service.previewResponse.ExpiresAt = expiresAt
	withDeviceAuthService(t, service)

	code := formRequest(t, httpPostDeviceAuthorizationCode, "/v0/ovdb/device_auth/code", url.Values{
		"client_id": {deviceauth4ovdb.ClientIDOvdbCLI}, "scope": {deviceauth4ovdb.ScopeAccountRead},
		"device_name": {"Test Mac"}, "os": {"darwin"}, "arch": {"arm64"}, "client_version": {"0.2.0"},
	})
	if code.Code != http.StatusOK || !strings.Contains(code.Body.String(), "BCDF-GHJK") {
		t.Fatalf("code response = %d %s", code.Code, code.Body.String())
	}
	assertNoStore(t, code)
	if service.startDevice.Name != "Test Mac" || service.startDevice.ClientVersion != "0.2.0" {
		t.Fatalf("start device metadata = %+v", service.startDevice)
	}

	preview := httptest.NewRecorder()
	previewRequest := httptest.NewRequest(http.MethodGet, "/v0/ovdb/device_auth/preview?user_code=BCDF-GHJK", nil)
	previewRequest.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	httpGetDeviceAuthorizationPreview(preview, previewRequest)
	if preview.Code != http.StatusOK || !strings.Contains(preview.Body.String(), "OpenVaultDB CLI") {
		t.Fatalf("preview response = %d %s", preview.Code, preview.Body.String())
	}

	token := formRequest(t, httpPostDeviceAuthorizationToken, "/v0/ovdb/device_auth/token", url.Values{
		"grant_type": {deviceauth4ovdb.DeviceGrantType}, "client_id": {deviceauth4ovdb.ClientIDOvdbCLI}, "device_code": {"device-secret"},
	})
	if token.Code != http.StatusOK || !strings.Contains(token.Body.String(), "ovdb_token") {
		t.Fatalf("token response = %d %s", token.Code, token.Body.String())
	}

	userinfoRequest := httptest.NewRequest(http.MethodGet, "/v0/ovdb/device_auth/userinfo", nil)
	userinfoRequest.Header.Set("Authorization", "Bearer ovdb_token")
	userinfoRequest.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	userinfo := httptest.NewRecorder()
	httpGetDeviceAuthorizationUserInfo(userinfo, userinfoRequest)
	if userinfo.Code != http.StatusOK || !strings.Contains(userinfo.Body.String(), "user-1") {
		t.Fatalf("userinfo response = %d %s", userinfo.Code, userinfo.Body.String())
	}

	revoke := formRequest(t, httpPostDeviceAuthorizationRevoke, "/v0/ovdb/device_auth/revoke", url.Values{"token": {"ovdb_token"}})
	if revoke.Code != http.StatusOK || service.revokedToken != "ovdb_token" {
		t.Fatalf("revoke response = %d token=%q", revoke.Code, service.revokedToken)
	}
}

func TestAuthorizedDevicesUseVerifiedSneatUser(t *testing.T) {
	setDeviceAuthProxySecret(t)
	service := new(fakeDeviceAuthService)
	withDeviceAuthService(t, service)
	originalContextVerify := verifyRequestAndCreateUserContext
	originalBodyVerify := verifyAuthenticatedRequestAndDecodeBody
	t.Cleanup(func() {
		verifyRequestAndCreateUserContext = originalContextVerify
		verifyAuthenticatedRequestAndDecodeBody = originalBodyVerify
	})
	verifyRequestAndCreateUserContext = func(_ http.ResponseWriter, r *http.Request, _ verify.RequestOptions) (facade.ContextWithUser, error) {
		return facade.NewContextWithUserID(r.Context(), "sneat-user-1"), nil
	}
	verifyAuthenticatedRequestAndDecodeBody = func(_ http.ResponseWriter, r *http.Request, _ verify.RequestOptions, request facade.Request) (facade.ContextWithUser, error) {
		if err := json.NewDecoder(r.Body).Decode(request); err != nil {
			return nil, err
		}
		return facade.NewContextWithUserID(r.Context(), "sneat-user-1"), nil
	}

	listRequest := httptest.NewRequest(http.MethodGet, "/v0/ovdb/device_auth/devices", nil)
	listRequest.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	list := httptest.NewRecorder()
	httpGetAuthorizedDevices(list, listRequest)
	if list.Code != http.StatusOK || service.listUserID != "sneat-user-1" {
		t.Fatalf("authorized devices = %d user=%q body=%s", list.Code, service.listUserID, list.Body.String())
	}
	assertNoStore(t, list)

	revokeRequest := httptest.NewRequest(http.MethodPost, "/v0/ovdb/device_auth/devices/revoke", strings.NewReader(`{"device_id":"dvc_test"}`))
	revokeRequest.Header.Set("Content-Type", "application/json")
	revokeRequest.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	revoke := httptest.NewRecorder()
	httpPostRevokeAuthorizedDevice(revoke, revokeRequest)
	if revoke.Code != http.StatusOK || service.revokedDeviceID != "dvc_test" || service.listUserID != "sneat-user-1" {
		t.Fatalf("revoke authorized device = %d user=%q device=%q body=%s", revoke.Code, service.listUserID, service.revokedDeviceID, revoke.Body.String())
	}
}

func TestDeviceAuthDecisionUsesVerifiedSneatUser(t *testing.T) {
	setDeviceAuthProxySecret(t)
	service := new(fakeDeviceAuthService)
	withDeviceAuthService(t, service)
	originalVerify := verifyAuthenticatedRequestAndDecodeBody
	t.Cleanup(func() { verifyAuthenticatedRequestAndDecodeBody = originalVerify })
	verifyAuthenticatedRequestAndDecodeBody = func(_ http.ResponseWriter, r *http.Request, _ verify.RequestOptions, request facade.Request) (facade.ContextWithUser, error) {
		if err := json.NewDecoder(r.Body).Decode(request); err != nil {
			return nil, err
		}
		return facade.NewContextWithUserID(r.Context(), "sneat-user-1"), nil
	}

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v0/ovdb/device_auth/decision", strings.NewReader(`{"user_code":"BCDF-GHJK","decision":"approve"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	httpPostDeviceAuthorizationDecision(recorder, request)
	if recorder.Code != http.StatusOK || service.decisionUserID != "sneat-user-1" {
		t.Fatalf("decision = %d user=%q body=%s", recorder.Code, service.decisionUserID, recorder.Body.String())
	}
}

func TestDeviceAuthHTTPErrors(t *testing.T) {
	setDeviceAuthProxySecret(t)
	missingProxy := httptest.NewRecorder()
	httpGetDeviceAuthorizationPreview(missingProxy, httptest.NewRequest(http.MethodGet, "/v0/ovdb/device_auth/preview", nil))
	if missingProxy.Code != http.StatusUnauthorized {
		t.Fatalf("missing proxy secret = %d %s", missingProxy.Code, missingProxy.Body.String())
	}
	t.Setenv(const4ovdb.EnvDeviceAuthProxySecret, "")
	unconfiguredProxy := httptest.NewRecorder()
	unconfiguredRequest := httptest.NewRequest(http.MethodGet, "/v0/ovdb/device_auth/preview", nil)
	unconfiguredRequest.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	httpGetDeviceAuthorizationPreview(unconfiguredProxy, unconfiguredRequest)
	if unconfiguredProxy.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured proxy secret = %d %s", unconfiguredProxy.Code, unconfiguredProxy.Body.String())
	}
	t.Setenv(const4ovdb.EnvDeviceAuthProxySecret, "test-proxy-secret")
	if err := (deviceAuthorizationDecisionRequest{}).Validate(); err == nil {
		t.Fatal("expected empty decision request rejection")
	}
	if err := (deviceAuthorizationDecisionRequest{UserCode: "BCDF-GHJK", Decision: "maybe"}).Validate(); err == nil {
		t.Fatal("expected invalid decision rejection")
	}
	if err := (deviceAuthorizationDecisionRequest{UserCode: "BCDF-GHJK", Decision: deviceauth4ovdb.DecisionApprove}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (authorizedDeviceRevocationRequest{}).Validate(); err == nil {
		t.Fatal("expected empty authorized-device revocation rejection")
	}
	service := &fakeDeviceAuthService{err: deviceauth4ovdb.ErrInvalidClient}
	withDeviceAuthService(t, service)
	response := formRequest(t, httpPostDeviceAuthorizationCode, "/v0/ovdb/device_auth/code", url.Values{"client_id": {"unknown"}})
	if response.Code != http.StatusUnauthorized || !strings.Contains(response.Body.String(), "invalid_client") {
		t.Fatalf("invalid client = %d %s", response.Code, response.Body.String())
	}

	service.err = nil
	service.outcome = deviceauth4ovdb.ExchangePending
	response = formRequest(t, httpPostDeviceAuthorizationToken, "/v0/ovdb/device_auth/token", url.Values{
		"grant_type": {deviceauth4ovdb.DeviceGrantType}, "client_id": {deviceauth4ovdb.ClientIDOvdbCLI}, "device_code": {"pending"},
	})
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "authorization_pending") {
		t.Fatalf("pending = %d %s", response.Code, response.Body.String())
	}

	missingBearer := httptest.NewRecorder()
	missingBearerRequest := httptest.NewRequest(http.MethodGet, "/v0/ovdb/device_auth/userinfo", nil)
	missingBearerRequest.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	httpGetDeviceAuthorizationUserInfo(missingBearer, missingBearerRequest)
	if missingBearer.Code != http.StatusUnauthorized || !strings.Contains(missingBearer.Body.String(), "invalid_token") {
		t.Fatalf("missing bearer = %d %s", missingBearer.Code, missingBearer.Body.String())
	}

	badContentType := httptest.NewRecorder()
	badContentTypeRequest := httptest.NewRequest(http.MethodPost, "/v0/ovdb/device_auth/code", strings.NewReader("client_id=ovdb-cli"))
	badContentTypeRequest.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	httpPostDeviceAuthorizationCode(badContentType, badContentTypeRequest)
	if badContentType.Code != http.StatusBadRequest {
		t.Fatalf("bad content type = %d", badContentType.Code)
	}

	service.err = errors.New("store unavailable")
	revocation := formRequest(t, httpPostDeviceAuthorizationRevoke, "/v0/ovdb/device_auth/revoke", url.Values{"token": {"token"}})
	if revocation.Code != http.StatusServiceUnavailable || !strings.Contains(revocation.Body.String(), "temporarily_unavailable") {
		t.Fatalf("failed revocation = %d %s", revocation.Code, revocation.Body.String())
	}
}

func withDeviceAuthService(t *testing.T, service deviceAuthService) {
	t.Helper()
	original := newDeviceAuthService
	t.Cleanup(func() { newDeviceAuthService = original })
	newDeviceAuthService = func(context.Context) (deviceAuthService, error) { return service, nil }
}

func formRequest(t *testing.T, handler http.HandlerFunc, path string, values url.Values) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set(deviceAuthProxySecretHeader, "test-proxy-secret")
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	return recorder
}

func setDeviceAuthProxySecret(t *testing.T) {
	t.Helper()
	t.Setenv(const4ovdb.EnvDeviceAuthProxySecret, "test-proxy-secret")
}

func assertNoStore(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("missing no-store headers: %v", recorder.Header())
	}
}
