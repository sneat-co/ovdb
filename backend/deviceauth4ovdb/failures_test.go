package deviceauth4ovdb

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

var (
	testNow     = time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	errStorage  = errors.New("storage is unavailable")
	errListing  = errors.New("listing is unavailable")
	testContext = context.Background()
)

func validAuthorization() *Authorization {
	return &Authorization{
		ClientID: ClientIDOvdbCLI, Scopes: []string{ScopeAccountRead}, Status: AuthorizationPending,
		CreatedAt: testNow, ExpiresAt: testNow.Add(time.Minute), PollIntervalSeconds: 5,
	}
}

func validToken() *AccessToken {
	return &AccessToken{
		AuthorizationID: "auth", ClientID: ClientIDOvdbCLI, UserID: "user-1", Scopes: []string{ScopeAccountRead},
		CreatedAt: testNow, ExpiresAt: testNow.Add(time.Hour),
	}
}

func TestInvalidRecordsAreRejected(t *testing.T) {
	badDevice := DeviceInfo{Name: "bad\nname"}
	for name, edit := range map[string]func(*Authorization){
		"scopes":   func(v *Authorization) { v.Scopes = nil },
		"device":   func(v *Authorization) { v.Device = badDevice },
		"expiry":   func(v *Authorization) { v.ExpiresAt = v.CreatedAt },
		"interval": func(v *Authorization) { v.PollIntervalSeconds = 0 },
	} {
		authorization := validAuthorization()
		if err := authorization.Validate(); err != nil {
			t.Fatal(err)
		}
		if edit(authorization); authorization.Validate() == nil {
			t.Errorf("authorization without valid %s was accepted", name)
		}
	}
	for name, edit := range map[string]func(*AccessToken){
		"client": func(v *AccessToken) { v.ClientID = "other" },
		"scopes": func(v *AccessToken) { v.Scopes = nil },
		"device": func(v *AccessToken) { v.Device = badDevice },
	} {
		token := validToken()
		if edit(token); token.Validate() == nil {
			t.Errorf("token without valid %s was accepted", name)
		}
	}
	if err := (UserCodeRef{AuthorizationID: "auth", ExpiresAt: testNow}).Validate(); err != nil {
		t.Error(err)
	}
}

func TestDefaultClockAndRandomSource(t *testing.T) {
	service, err := NewService(&fakeStore{}, Config{Pepper: make([]byte, 32), PublicOrigin: "https://cloud.openvaultdb.com"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.Start(testContext, ClientIDOvdbCLI, nil, DeviceInfo{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Start(testContext, ClientIDOvdbCLI, nil, DeviceInfo{})
	if err != nil || first.DeviceCode == second.DeviceCode {
		t.Errorf("codes = %q, %q, %v", first.DeviceCode, second.DeviceCode, err)
	}
	if _, err = service.Preview(testContext, second.UserCode); err != nil {
		t.Errorf("a new code has expired: %v", err)
	}
}

func TestRandomSourceFailures(t *testing.T) {
	for _, available := range []int{0, 32} {
		service := newTestService(t, &fakeStore{}, testNow)
		service.random = bytes.NewReader(make([]byte, available))
		if got, err := service.Start(testContext, ClientIDOvdbCLI, nil, DeviceInfo{}); err == nil {
			t.Errorf("%d random bytes: started %+v", available, got)
		}
	}
	service := newTestService(t, &fakeStore{exchange: ExchangeResult{Outcome: ExchangeIssued}}, testNow)
	service.random = strings.NewReader("")
	if got, _, err := service.Exchange(testContext, ClientIDOvdbCLI, "device-code"); err == nil {
		t.Errorf("issued %+v without randomness", got)
	}
}

// collidingStore refuses the first codes.
type collidingStore struct {
	fakeStore
	collisions int
}

func (s *collidingStore) CreateAuthorization(ctx context.Context, authorizationID, userCodeID string, authorization *Authorization, ref *UserCodeRef) error {
	if s.collisions--; s.collisions >= 0 {
		return ErrLookupCollision
	}
	return s.fakeStore.CreateAuthorization(ctx, authorizationID, userCodeID, authorization, ref)
}

func TestCodeCollisionsAreRetried(t *testing.T) {
	for collisions, ok := range map[int]bool{maxUserCodeAttempts - 1: true, maxUserCodeAttempts: false} {
		service := newTestService(t, &collidingStore{collisions: collisions}, testNow)
		if _, err := service.Start(testContext, ClientIDOvdbCLI, nil, DeviceInfo{}); (err == nil) != ok {
			t.Errorf("%d collisions: %v", collisions, err)
		}
	}
}

func TestStorageFailuresReachTheCaller(t *testing.T) {
	service := newTestService(t, &fakeStore{err: errStorage}, testNow)
	for name, call := range map[string]func() error{
		"start":        func() error { _, err := service.Start(testContext, ClientIDOvdbCLI, nil, DeviceInfo{}); return err },
		"preview":      func() error { _, err := service.Preview(testContext, "BCDF-BCDF"); return err },
		"exchange":     func() error { _, _, err := service.Exchange(testContext, ClientIDOvdbCLI, "code"); return err },
		"authenticate": func() error { _, err := service.Authenticate(testContext, "token"); return err },
		"list":         func() error { _, err := service.ListAuthorizedDevices(testContext, "user-1"); return err },
		"revoke":       func() error { return service.RevokeAuthorizedDevice(testContext, "user-1", "dvc_1") },
	} {
		if err := call(); !errors.Is(err, errStorage) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// partialStore fails only the second storage operation of a method.
type partialStore struct{ fakeStore }

func (s *partialStore) TouchAccessToken(context.Context, string, time.Time) error { return errStorage }

func (s *partialStore) ListAccessTokens(context.Context, string, int) ([]StoredAccessToken, error) {
	return nil, errListing
}

func TestLaterStorageFailuresReachTheCaller(t *testing.T) {
	service := newTestService(t, &partialStore{fakeStore{token: validToken()}}, testNow)
	if identity, err := service.Authenticate(testContext, "token"); !errors.Is(err, errStorage) || identity.Subject != "" {
		t.Errorf("authenticate = %+v, %v", identity, err)
	}
	if err := service.RevokeAuthorizedDevice(testContext, "user-1", "dvc_1"); !errors.Is(err, errListing) {
		t.Errorf("revoke = %v", err)
	}
}

func TestPreviewOfUnusableAuthorizations(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*Authorization)
		want error
	}{
		"expired":        {func(v *Authorization) { v.ExpiresAt = testNow }, ErrAuthorizationExpired},
		"retired client": {func(v *Authorization) { v.ClientID = "other" }, ErrInvalidClient},
		"retired scope":  {func(v *Authorization) { v.Scopes = []string{"other"} }, ErrInvalidScope},
	} {
		authorization := validAuthorization()
		tc.edit(authorization)
		service := newTestService(t, &fakeStore{authorization: authorization}, testNow)
		if _, err := service.Preview(testContext, "BCDF-BCDF"); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPreviewExplainsEveryScopeThatCanBeRequested(t *testing.T) {
	client, _ := RegisteredClient(ClientIDOvdbCLI)
	authorization := validAuthorization()
	authorization.Scopes = client.AllowedScopes
	service := newTestService(t, &fakeStore{authorization: authorization}, testNow)
	preview, err := service.Preview(testContext, "BCDF-BCDF")
	if err != nil || len(preview.Scopes) != len(client.AllowedScopes) {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	for i, scope := range preview.Scopes {
		if scope.Name != client.AllowedScopes[i] || scope.Description == "" || scope.Risk == "" {
			t.Errorf("scope = %+v", scope)
		}
	}
}

func TestExchangeNeedsADeviceCode(t *testing.T) {
	service := newTestService(t, &fakeStore{}, testNow)
	if _, outcome, err := service.Exchange(testContext, ClientIDOvdbCLI, " "); outcome != ExchangeInvalid || !errors.Is(err, ErrAuthorizationNotFound) {
		t.Errorf("exchange = %v, %v", outcome, err)
	}
}

func TestUnusableDevicesAreNotListed(t *testing.T) {
	retiredClient, retiredScope := validToken(), validToken()
	retiredClient.ClientID = "other"
	retiredScope.Scopes = []string{"other"}
	for name, token := range map[string]*AccessToken{"no token": nil, "retired client": retiredClient, "retired scope": retiredScope} {
		service := newTestService(t, &fakeStore{listed: []StoredAccessToken{{ID: "t", Token: token}}}, testNow)
		if got, err := service.ListAuthorizedDevices(testContext, "user-1"); err == nil {
			t.Errorf("%s: listed %+v", name, got)
		}
	}
}

func TestOnlyLegacyTokensAreMatchedByAuthorization(t *testing.T) {
	store := &fakeStore{}
	service := newTestService(t, store, testNow)
	named, other := validToken(), validToken()
	named.DeviceID = "dvc_named"
	other.AuthorizationID = "another"
	store.listed = []StoredAccessToken{{ID: "empty"}, {ID: "named", Token: named}, {ID: "other", Token: other}}
	if err := service.RevokeAuthorizedDevice(testContext, "user-1", service.deviceID("auth")); !errors.Is(err, ErrAuthorizedDeviceNotFound) || store.revokedForUser {
		t.Errorf("revoke = %v, revoked %v", err, store.revokedForUser)
	}
}
