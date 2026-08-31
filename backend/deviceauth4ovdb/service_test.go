// Copyright 2026 Sneat
package deviceauth4ovdb

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeStore struct {
	authorization *Authorization
	exchange      ExchangeResult
	token         *AccessToken
	created       bool
	decided       bool
	revoked       bool
	touched       bool
	err           error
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
		token.Scopes = []string{ScopeAccountRead}
		f.exchange.Token = token
	}
	return f.exchange, nil
}

func (f *fakeStore) GetAccessToken(context.Context, string, time.Time) (*AccessToken, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.token, nil
}

func (f *fakeStore) RevokeAccessToken(context.Context, string, time.Time) error {
	f.revoked = true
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

	started, err := service.Start(context.Background(), ClientIDOvdbCLI, []string{ScopeAccountRead})
	if err != nil {
		t.Fatal(err)
	}
	if !store.created || started.UserCode != "BCDF-GHJK" || !strings.HasPrefix(started.DeviceCode, "AAAA") {
		t.Fatalf("unexpected authorization start: %+v", started)
	}
	if started.VerificationURI != "https://cloud.openvaultdb.com/device" || started.ExpiresIn != 600 || started.Interval != 5 {
		t.Fatalf("unexpected device metadata: %+v", started)
	}

	preview, err := service.Preview(context.Background(), started.UserCode)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Client.ID != ClientIDOvdbCLI || preview.Client.Name != "OpenVaultDB CLI" || len(preview.Scopes) != 1 {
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
	if _, err := service.Start(context.Background(), "unknown", nil); !errors.Is(err, ErrInvalidClient) {
		t.Fatalf("unknown client = %v", err)
	}
	if _, err := service.Start(context.Background(), ClientIDOvdbCLI, []string{"account:write"}); !errors.Is(err, ErrInvalidScope) {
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
	if details, err := scopeDetails([]string{ScopeAccountRead}); err != nil || details[0].Risk != "low" {
		t.Fatalf("scope detail = %+v, %v", details, err)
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
