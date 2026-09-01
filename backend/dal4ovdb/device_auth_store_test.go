// Copyright 2026 Sneat
package dal4ovdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
)

func TestDeviceAuthStoreLifecycleAndPolling(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	store, err := NewDeviceAuthStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	authorization := &deviceauth4ovdb.Authorization{
		ClientID: deviceauth4ovdb.ClientIDOvdbCLI, Scopes: []string{deviceauth4ovdb.ScopeAccountRead},
		Device: deviceauth4ovdb.DeviceInfo{Name: "Test Mac", OS: "darwin", Arch: "arm64", ClientVersion: "0.2.0"},
		Status: deviceauth4ovdb.AuthorizationPending, CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute), PollIntervalSeconds: 5,
	}
	ref := &deviceauth4ovdb.UserCodeRef{AuthorizationID: "device-hash", ExpiresAt: authorization.ExpiresAt}
	if err = store.CreateAuthorization(ctx, "device-hash", "user-hash", authorization, ref); err != nil {
		t.Fatal(err)
	}
	if err = store.CreateAuthorization(ctx, "device-hash", "other-user", authorization, ref); !errors.Is(err, deviceauth4ovdb.ErrLookupCollision) {
		t.Fatalf("duplicate authorization = %v", err)
	}
	preview, err := store.GetAuthorizationByUserCode(ctx, "user-hash")
	if err != nil || preview.Status != deviceauth4ovdb.AuthorizationPending {
		t.Fatalf("preview = %+v, %v", preview, err)
	}

	pending, err := store.ExchangeAuthorization(ctx, "device-hash", "unused-1", deviceauth4ovdb.ClientIDOvdbCLI, &deviceauth4ovdb.AccessToken{}, now)
	if err != nil || pending.Outcome != deviceauth4ovdb.ExchangePending {
		t.Fatalf("first poll = %+v, %v", pending, err)
	}
	slow, err := store.ExchangeAuthorization(ctx, "device-hash", "unused-2", deviceauth4ovdb.ClientIDOvdbCLI, &deviceauth4ovdb.AccessToken{}, now.Add(time.Second))
	if err != nil || slow.Outcome != deviceauth4ovdb.ExchangeSlowDown {
		t.Fatalf("fast poll = %+v, %v", slow, err)
	}

	if err = store.DecideAuthorization(ctx, "user-hash", "user-1", deviceauth4ovdb.DecisionApprove, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	token := &deviceauth4ovdb.AccessToken{
		DeviceID: "dvc_test", ClientID: deviceauth4ovdb.ClientIDOvdbCLI,
		CreatedAt: now.Add(3 * time.Second), ExpiresAt: now.Add(365 * 24 * time.Hour),
	}
	issued, err := store.ExchangeAuthorization(ctx, "device-hash", "token-hash", deviceauth4ovdb.ClientIDOvdbCLI, token, now.Add(3*time.Second))
	if err != nil || issued.Outcome != deviceauth4ovdb.ExchangeIssued || issued.Token.UserID != "user-1" {
		t.Fatalf("issued = %+v, %v", issued, err)
	}
	replay, err := store.ExchangeAuthorization(ctx, "device-hash", "token-hash-2", deviceauth4ovdb.ClientIDOvdbCLI, token, now.Add(4*time.Second))
	if err != nil || replay.Outcome != deviceauth4ovdb.ExchangeConsumed {
		t.Fatalf("replay = %+v, %v", replay, err)
	}

	loaded, err := store.GetAccessToken(ctx, "token-hash", now.Add(5*time.Second))
	if err != nil || loaded.UserID != "user-1" || loaded.Device.Name != "Test Mac" {
		t.Fatalf("load token = %+v, %v", loaded, err)
	}
	listed, err := store.ListAccessTokens(ctx, "user-1", 10)
	if err != nil || len(listed) != 1 || listed[0].ID != "token-hash" {
		t.Fatalf("list user tokens = %+v, %v", listed, err)
	}
	byDevice, err := store.GetAccessTokenByDeviceID(ctx, "dvc_test")
	if err != nil || byDevice.ID != "token-hash" {
		t.Fatalf("get token by device = %+v, %v", byDevice, err)
	}
	if err = store.RevokeAccessTokenForUser(ctx, "token-hash", "other-user", now.Add(6*time.Second)); !errors.Is(err, deviceauth4ovdb.ErrAuthorizedDeviceNotFound) {
		t.Fatalf("foreign user revocation = %v", err)
	}
	if err = store.TouchAccessToken(ctx, "token-hash", now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err = store.RevokeAccessTokenForUser(ctx, "token-hash", "user-1", now.Add(7*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err = store.RevokeAccessToken(ctx, "token-hash", now.Add(7*time.Second)); err != nil {
		t.Fatalf("second token revocation should be idempotent: %v", err)
	}
	if _, err = store.GetAccessToken(ctx, "token-hash", now.Add(8*time.Second)); !errors.Is(err, deviceauth4ovdb.ErrInvalidToken) {
		t.Fatalf("revoked token = %v", err)
	}
	if err = store.RevokeAccessToken(ctx, "missing", now); err != nil {
		t.Fatalf("unknown token revocation should be idempotent: %v", err)
	}
	if _, err = store.GetAccessTokenByDeviceID(ctx, "missing"); !errors.Is(err, deviceauth4ovdb.ErrAuthorizedDeviceNotFound) {
		t.Fatalf("unknown authorized device = %v", err)
	}
}

func TestDeviceAuthStoreDecisionAndExpiryOutcomes(t *testing.T) {
	store, err := NewDeviceAuthStore(dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	create := func(id, userRef string, status deviceauth4ovdb.AuthorizationStatus, expiresAt time.Time) {
		authorization := &deviceauth4ovdb.Authorization{
			ClientID: deviceauth4ovdb.ClientIDOvdbCLI, Scopes: []string{deviceauth4ovdb.ScopeAccountRead}, Status: status,
			CreatedAt: now.Add(-time.Minute), ExpiresAt: expiresAt, PollIntervalSeconds: 5,
		}
		if status == deviceauth4ovdb.AuthorizationApproved {
			authorization.UserID = "user-1"
		}
		if createErr := store.CreateAuthorization(ctx, id, userRef, authorization, &deviceauth4ovdb.UserCodeRef{AuthorizationID: id, ExpiresAt: expiresAt}); createErr != nil {
			t.Fatal(createErr)
		}
	}
	create("denied", "denied-user", deviceauth4ovdb.AuthorizationPending, now.Add(time.Minute))
	if err = store.DecideAuthorization(ctx, "denied-user", "user-1", deviceauth4ovdb.DecisionDeny, now); err != nil {
		t.Fatal(err)
	}
	result, err := store.ExchangeAuthorization(ctx, "denied", "unused", deviceauth4ovdb.ClientIDOvdbCLI, &deviceauth4ovdb.AccessToken{}, now)
	if err != nil || result.Outcome != deviceauth4ovdb.ExchangeDenied {
		t.Fatalf("denied exchange = %+v, %v", result, err)
	}
	if err = store.DecideAuthorization(ctx, "denied-user", "user-1", deviceauth4ovdb.DecisionApprove, now); !errors.Is(err, deviceauth4ovdb.ErrAuthorizationDecided) {
		t.Fatalf("second decision = %v", err)
	}

	create("expired", "expired-user", deviceauth4ovdb.AuthorizationPending, now)
	if err = store.DecideAuthorization(ctx, "expired-user", "user-1", deviceauth4ovdb.DecisionApprove, now); !errors.Is(err, deviceauth4ovdb.ErrAuthorizationExpired) {
		t.Fatalf("expired decision = %v", err)
	}
	result, err = store.ExchangeAuthorization(ctx, "expired", "unused", deviceauth4ovdb.ClientIDOvdbCLI, &deviceauth4ovdb.AccessToken{}, now)
	if err != nil || result.Outcome != deviceauth4ovdb.ExchangeExpired {
		t.Fatalf("expired exchange = %+v, %v", result, err)
	}
	if _, err = store.GetAuthorizationByUserCode(ctx, "missing"); !errors.Is(err, deviceauth4ovdb.ErrAuthorizationNotFound) {
		t.Fatalf("missing preview = %v", err)
	}
}

func TestDeviceAuthStoreValidation(t *testing.T) {
	if _, err := NewDeviceAuthStore(nil); err == nil {
		t.Fatal("expected nil database rejection")
	}
	store, err := NewDeviceAuthStore(dalgo2memory.New(dalgo2memory.FirestoreProfile()))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CreateAuthorization(context.Background(), "", "", nil, nil); err == nil {
		t.Fatal("expected invalid authorization rejection")
	}
	if _, err = store.ListAccessTokens(context.Background(), "", 0); err == nil {
		t.Fatal("expected invalid access token list request rejection")
	}
	if cloneDeviceAuthorization(nil) != nil || cloneAccessToken(nil) != nil {
		t.Fatal("nil clones must remain nil")
	}
}
