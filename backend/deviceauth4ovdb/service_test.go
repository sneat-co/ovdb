// Copyright 2026 Sneat
package deviceauth4ovdb

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type fakeStore struct {
	authorization  *Authorization
	exchange       ExchangeResult
	token          *AccessToken
	deviceToken    *StoredAccessToken
	listed         []StoredAccessToken
	created        bool
	decided        bool
	revoked        bool
	revokedForUser bool
	touched        bool
	err            error
}

func (f *fakeStore) CreateAuthorization(_ context.Context, _, _ string, authorization *Authorization, _ *UserCodeRef) error {
	if f.err != nil {
		return f.err
	}
	f.created = true
	f.authorization = authorization
	return nil
}

func (f *fakeStore) GetAuthorizationByUserCode(context.Context, string) (*Authorization, error) {
	return f.authorization, f.err
}

func (f *fakeStore) DecideAuthorization(context.Context, string, string, Decision, time.Time) error {
	f.decided = true
	return f.err
}

func (f *fakeStore) ExchangeAuthorization(_ context.Context, authorizationID, _ string, _ string, token *AccessToken, _ time.Time) (ExchangeResult, error) {
	if f.err != nil {
		return ExchangeResult{}, f.err
	}
	if f.exchange.Outcome == ExchangeIssued {
		token.AuthorizationID = authorizationID
		token.UserID = "user-1"
		if f.authorization != nil {
			token.Scopes = append([]string(nil), f.authorization.Scopes...)
		}
		f.exchange.Token = token
		f.token = token
	}
	return f.exchange, nil
}

func (f *fakeStore) GetAccessToken(context.Context, string, time.Time) (*AccessToken, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.token, nil
}

func (f *fakeStore) GetAccessTokenByDeviceID(context.Context, string) (*StoredAccessToken, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.deviceToken == nil {
		return nil, ErrAuthorizedDeviceNotFound
	}
	return f.deviceToken, nil
}

func (f *fakeStore) ListAccessTokens(context.Context, string, int) ([]StoredAccessToken, error) {
	return f.listed, f.err
}

func (f *fakeStore) RevokeAccessToken(context.Context, string, time.Time) error {
	f.revoked = true
	return f.err
}

func (f *fakeStore) RevokeAccessTokenForUser(context.Context, string, string, time.Time) error {
	f.revokedForUser = true
	return f.err
}

func (f *fakeStore) TouchAccessToken(context.Context, string, time.Time) error {
	f.touched = true
	return f.err
}

func TestServiceJourney(t *testing.T) {
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{}
	service := newTestService(t, store, now)

	device := DeviceInfo{Name: " Test Mac ", OS: "darwin", Arch: "arm64", ClientVersion: "0.2.0"}
	started, err := service.Start(context.Background(), ClientIDOvdbCLI, []string{ScopeAccountRead}, device)
	if err != nil {
		t.Fatal(err)
	}
	if !store.created || started.UserCode != "BCDF-GHJK" || !strings.HasPrefix(started.DeviceCode, "AAAA") {
		t.Fatalf("unexpected authorization start: %+v", started)
	}
	if started.VerificationURI != "https://cloud.openvaultdb.com/device" || started.ExpiresIn != 600 || started.Interval != 5 {
		t.Fatalf("unexpected device metadata: %+v", started)
	}
	if store.authorization.Device.Name != "Test Mac" {
		t.Fatalf("stored device metadata = %+v", store.authorization.Device)
	}

	preview, err := service.Preview(context.Background(), started.UserCode)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Client.ID != ClientIDOvdbCLI || preview.Client.Name != "OpenVaultDB CLI" || len(preview.Scopes) != 1 || preview.Device.OS != "darwin" {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	if err = service.Decide(context.Background(), started.UserCode, "user-1", DecisionApprove); err != nil || !store.decided {
		t.Fatalf("decide failed: %v", err)
	}

	store.exchange = ExchangeResult{Outcome: ExchangePending}
	if _, outcome, exchangeErr := service.Exchange(context.Background(), ClientIDOvdbCLI, started.DeviceCode); exchangeErr != nil || outcome != ExchangePending {
		t.Fatalf("pending exchange = %s, %v", outcome, exchangeErr)
	}
	store.exchange = ExchangeResult{Outcome: ExchangeIssued}
	response, outcome, err := service.Exchange(context.Background(), ClientIDOvdbCLI, started.DeviceCode)
	if err != nil || outcome != ExchangeIssued || !strings.HasPrefix(response.AccessToken, "ovdb_") {
		t.Fatalf("issued exchange = %+v, %s, %v", response, outcome, err)
	}
	if response.ExpiresIn != 31_536_000 || response.Scope != ScopeAccountRead {
		t.Fatalf("unexpected token response: %+v", response)
	}
	if store.exchange.Token == nil || !strings.HasPrefix(store.exchange.Token.DeviceID, "dvc_") {
		t.Fatalf("issued token has no public device identity: %+v", store.exchange.Token)
	}

	store.token = &AccessToken{
		AuthorizationID: "auth", ClientID: ClientIDOvdbCLI, UserID: "user-1",
		Scopes: []string{ScopeAccountRead}, CreatedAt: now, ExpiresAt: now.Add(365 * 24 * time.Hour),
	}
	identity, err := service.Authenticate(context.Background(), response.AccessToken)
	if err != nil || !store.touched || identity.Subject != "user-1" || identity.ClientID != ClientIDOvdbCLI {
		t.Fatalf("authenticate = %+v, %v", identity, err)
	}
	if err = service.Revoke(context.Background(), response.AccessToken); err != nil || !store.revoked {
		t.Fatalf("revoke = %v", err)
	}

	active := &AccessToken{
		AuthorizationID: "auth-active", DeviceID: "dvc_active", ClientID: ClientIDOvdbCLI, UserID: "user-1",
		Device: device.Normalize(), Scopes: []string{ScopeAccountRead}, CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
	}
	revokedAt := now.Add(-time.Minute)
	revoked := *active
	revoked.AuthorizationID = "auth-revoked"
	revoked.DeviceID = "dvc_revoked"
	revoked.CreatedAt = now.Add(-2 * time.Hour)
	revoked.RevokedAt = &revokedAt
	expired := *active
	expired.AuthorizationID = "auth-expired"
	expired.DeviceID = "dvc_expired"
	expired.CreatedAt = now.Add(-3 * time.Hour)
	expired.ExpiresAt = now.Add(-time.Hour)
	store.listed = []StoredAccessToken{
		{ID: "token-revoked", Token: &revoked},
		{ID: "token-expired", Token: &expired},
		{ID: "token-active", Token: active},
	}
	devices, err := service.ListAuthorizedDevices(context.Background(), "user-1")
	if err != nil || len(devices.Devices) != 3 {
		t.Fatalf("list authorized devices = %+v, %v", devices, err)
	}
	if devices.Devices[0].ID != "dvc_active" || devices.Devices[0].Status != AuthorizedDeviceActive || !devices.Devices[0].CanRevoke {
		t.Fatalf("active authorized device = %+v", devices.Devices[0])
	}
	if devices.Devices[1].Status != AuthorizedDeviceRevoked || devices.Devices[1].CanRevoke {
		t.Fatalf("revoked authorized device = %+v", devices.Devices[1])
	}
	if devices.Devices[2].Status != AuthorizedDeviceExpired || devices.Devices[2].CanRevoke {
		t.Fatalf("expired authorized device = %+v", devices.Devices[2])
	}
	store.deviceToken = &StoredAccessToken{ID: "token-active", Token: active}
	if err = service.RevokeAuthorizedDevice(context.Background(), "user-1", "dvc_active"); err != nil || !store.revokedForUser {
		t.Fatalf("revoke authorized device = %v", err)
	}
}

func TestAuthorizedDeviceIsolationLegacyAndLimit(t *testing.T) {
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{}
	service := newTestService(t, store, now)

	foreign := &AccessToken{
		AuthorizationID: "foreign-auth", DeviceID: "dvc_foreign", ClientID: ClientIDOvdbCLI, UserID: "other-user",
		Scopes: []string{ScopeAccountRead}, CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
	}
	store.deviceToken = &StoredAccessToken{ID: "foreign-token", Token: foreign}
	if err := service.RevokeAuthorizedDevice(context.Background(), "user-1", "dvc_foreign"); !errors.Is(err, ErrAuthorizedDeviceNotFound) || store.revokedForUser {
		t.Fatalf("foreign authorized device revocation = %v revoked=%t", err, store.revokedForUser)
	}

	legacy := *foreign
	legacy.AuthorizationID = "legacy-auth"
	legacy.DeviceID = ""
	legacy.UserID = "user-1"
	store.deviceToken = nil
	store.listed = []StoredAccessToken{{ID: "legacy-token", Token: &legacy}}
	if err := service.RevokeAuthorizedDevice(context.Background(), "user-1", service.deviceID("legacy-auth")); err != nil || !store.revokedForUser {
		t.Fatalf("legacy authorized device revocation = %v revoked=%t", err, store.revokedForUser)
	}

	store.revokedForUser = false
	store.listed = make([]StoredAccessToken, authorizedDevicesLimit+1)
	for i := range store.listed {
		token := legacy
		token.AuthorizationID = fmt.Sprintf("auth-%d", i)
		token.CreatedAt = now.Add(-time.Duration(i) * time.Minute)
		store.listed[i] = StoredAccessToken{ID: fmt.Sprintf("token-%d", i), Token: &token}
	}
	devices, err := service.ListAuthorizedDevices(context.Background(), "user-1")
	if err != nil || !devices.HasMore || len(devices.Devices) != authorizedDevicesLimit {
		t.Fatalf("bounded authorized device list = %d more=%t err=%v", len(devices.Devices), devices.HasMore, err)
	}
	if _, err := service.ListAuthorizedDevices(context.Background(), ""); !errors.Is(err, ErrAuthorizedDeviceNotFound) {
		t.Fatalf("empty user device list = %v", err)
	}
}

func TestDemoWriteDeviceAuthorizationJourney(t *testing.T) {
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{exchange: ExchangeResult{Outcome: ExchangeIssued}}
	service := newTestService(t, store, now)

	started, err := service.Start(context.Background(), ClientIDOvdbCLI, []string{ScopeDemoWrite}, DeviceInfo{Name: "Demo CLI", OS: "darwin"})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := service.Preview(context.Background(), started.UserCode)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Scopes) != 1 || preview.Scopes[0].Name != ScopeDemoWrite || preview.Scopes[0].Risk != "high" || !strings.Contains(preview.Scopes[0].Description, "one-hour") {
		t.Fatalf("demo scope preview=%+v", preview.Scopes)
	}
	if err = service.Decide(context.Background(), started.UserCode, "user-1", DecisionApprove); err != nil {
		t.Fatal(err)
	}
	response, outcome, err := service.Exchange(context.Background(), ClientIDOvdbCLI, started.DeviceCode)
	if err != nil || outcome != ExchangeIssued || response.Scope != ScopeDemoWrite {
		t.Fatalf("demo exchange=%+v outcome=%s err=%v", response, outcome, err)
	}
	identity, err := service.Authenticate(context.Background(), response.AccessToken)
	if err != nil || identity.Scope != ScopeDemoWrite || identity.Subject != "user-1" {
		t.Fatalf("demo authenticate=%+v err=%v", identity, err)
	}
	store.listed = []StoredAccessToken{{ID: "demo-token", Token: store.exchange.Token}}
	devices, err := service.ListAuthorizedDevices(context.Background(), "user-1")
	if err != nil || len(devices.Devices) != 1 || len(devices.Devices[0].Scopes) != 1 || devices.Devices[0].Scopes[0].Name != ScopeDemoWrite {
		t.Fatalf("demo devices=%+v err=%v", devices, err)
	}
}

func TestServiceValidationAndErrors(t *testing.T) {
	pepper := bytes.Repeat([]byte{1}, 32)
	if _, err := NewService(nil, Config{Pepper: pepper, PublicOrigin: "https://cloud.openvaultdb.com"}); err == nil {
		t.Fatal("expected nil store rejection")
	}
	store := &fakeStore{}
	if _, err := NewService(store, Config{Pepper: []byte("short"), PublicOrigin: "https://cloud.openvaultdb.com"}); err == nil {
		t.Fatal("expected short pepper rejection")
	}
	for _, origin := range []string{"http://cloud.openvaultdb.com", "https://cloud.openvaultdb.com/path", "not a url"} {
		if _, err := NewService(store, Config{Pepper: pepper, PublicOrigin: origin}); err == nil {
			t.Fatalf("expected origin %q rejection", origin)
		}
	}
	if _, err := DecodePepper("not-base64"); err == nil {
		t.Fatal("expected invalid base64 pepper rejection")
	}
	if _, err := DecodePepper(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Fatal("expected decoded short pepper rejection")
	}
	if decoded, err := DecodePepper(base64.StdEncoding.EncodeToString(pepper)); err != nil || len(decoded) != 32 {
		t.Fatalf("decode pepper = %d, %v", len(decoded), err)
	}

	service := newTestService(t, store, time.Now().UTC())
	if _, err := service.Start(context.Background(), "unknown", nil, DeviceInfo{}); !errors.Is(err, ErrInvalidClient) {
		t.Fatalf("unknown client = %v", err)
	}
	if _, err := service.Start(context.Background(), ClientIDOvdbCLI, []string{"account:write"}, DeviceInfo{}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("invalid scope = %v", err)
	}
	if _, err := service.Preview(context.Background(), "short"); !errors.Is(err, ErrAuthorizationNotFound) {
		t.Fatalf("short code = %v", err)
	}
	store.authorization = &Authorization{
		ClientID: ClientIDOvdbCLI, Scopes: []string{ScopeAccountRead}, Status: AuthorizationConsumed,
		UserID: "user-1", CreatedAt: time.Now().Add(-time.Minute), ExpiresAt: time.Now().Add(time.Minute), PollIntervalSeconds: 5,
	}
	if _, err := service.Preview(context.Background(), "BCDF-BCDF"); !errors.Is(err, ErrAuthorizationDecided) {
		t.Fatalf("decided preview = %v", err)
	}
	if err := service.Decide(context.Background(), "bad", "user", DecisionApprove); !errors.Is(err, ErrAuthorizationNotFound) {
		t.Fatalf("invalid decision code = %v", err)
	}
	if err := service.Decide(context.Background(), "BCDF-BCDF", "user", "maybe"); err == nil {
		t.Fatal("expected invalid decision rejection")
	}
	if _, outcome, err := service.Exchange(context.Background(), "unknown", "device"); !errors.Is(err, ErrInvalidClient) || outcome != ExchangeInvalid {
		t.Fatalf("invalid exchange = %s, %v", outcome, err)
	}
	if _, err := service.Authenticate(context.Background(), ""); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("empty authentication token = %v", err)
	}
	if err := service.Revoke(context.Background(), ""); err != nil {
		t.Fatalf("empty revocation should be idempotent: %v", err)
	}
	if _, err := service.Start(context.Background(), ClientIDOvdbCLI, nil, DeviceInfo{Name: strings.Repeat("x", 121)}); err == nil {
		t.Fatal("expected oversized device metadata rejection")
	}
	if err := service.RevokeAuthorizedDevice(context.Background(), "user-1", "bad"); !errors.Is(err, ErrAuthorizedDeviceNotFound) {
		t.Fatalf("invalid authorized device id = %v", err)
	}
}

func TestModelsValidation(t *testing.T) {
	if _, ok := RegisteredClient("unknown"); ok {
		t.Fatal("unexpected registered client")
	}
	if err := (Authorization{}).Validate(); err == nil {
		t.Fatal("expected empty authorization rejection")
	}
	now := time.Now().UTC()
	authorization := Authorization{
		ClientID: ClientIDOvdbCLI, Scopes: []string{ScopeAccountRead}, Status: AuthorizationApproved,
		CreatedAt: now, ExpiresAt: now.Add(time.Minute), PollIntervalSeconds: 5,
	}
	if err := authorization.Validate(); err == nil {
		t.Fatal("expected approved authorization without user rejection")
	}
	authorization.UserID = "user-1"
	if err := authorization.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (UserCodeRef{}).Validate(); err == nil {
		t.Fatal("expected empty user-code reference rejection")
	}
	if err := (AccessToken{}).Validate(); err == nil {
		t.Fatal("expected empty access-token rejection")
	}
	token := AccessToken{
		AuthorizationID: "auth", ClientID: ClientIDOvdbCLI, UserID: "user-1", Scopes: []string{ScopeAccountRead},
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := token.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (DeviceInfo{Name: "bad\nname"}).Validate(); err == nil {
		t.Fatal("expected control character in device metadata to fail")
	}
	if details, err := scopeDetails([]string{ScopeAccountRead}); err != nil || details[0].Risk != "low" {
		t.Fatalf("scope detail = %+v, %v", details, err)
	}
	if details, err := scopeDetails([]string{ScopeDemoWrite}); err != nil || details[0].Risk != "high" || !strings.Contains(details[0].Description, "Create or repoint") {
		t.Fatalf("demo scope detail = %+v, %v", details, err)
	}
	if _, err := scopeDetails([]string{"unknown"}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("unknown scope detail = %v", err)
	}
	if got := formatUserCode("bcdfghjk"); got != "BCDF-GHJK" {
		t.Fatalf("formatted code = %q", got)
	}
}

func newTestService(t *testing.T, store Store, now time.Time) *Service {
	t.Helper()
	randomBytes := bytes.Repeat([]byte{0}, 256)
	for i := 0; i < 8; i++ {
		randomBytes[32+i] = byte(i)
	}
	service, err := NewService(store, Config{
		Pepper: bytes.Repeat([]byte{1}, 32), PublicOrigin: "https://cloud.openvaultdb.com",
		Now: func() time.Time { return now }, Random: bytes.NewReader(randomBytes),
	})
	if err != nil {
		t.Fatal(err)
	}
	return service
}
