package token4ovdb

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
)

// testKey is an RSA key with its PKCS#1 PEM encoding. The tests share it, as it
// takes a while to generate one.
var testKey = sync.OnceValues(func() (*rsa.PrivateKey, []byte) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key, pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
})

func generateTestKey(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	return testKey()
}

func TestNewMinter_errors(t *testing.T) {
	_, pemKey := generateTestKey(t)
	if _, err := NewMinter("", pemKey); err == nil {
		t.Error("expected error for empty app ID")
	}
	if _, err := NewMinter("123", nil); err == nil {
		t.Error("expected error for empty private key")
	}
	if _, err := NewMinter("123", []byte("not a key")); err == nil {
		t.Error("expected error for garbage private key")
	}
	if _, err := NewMinter("123", []byte("-----BEGIN RSA PRIVATE KEY-----\ngarbage\n-----END RSA PRIVATE KEY-----")); err == nil {
		t.Error("expected error for invalid PEM key")
	}
}

func TestNewMinter_acceptsBase64EncodedPEM(t *testing.T) {
	_, pemKey := generateTestKey(t)
	encoded := base64.StdEncoding.EncodeToString(pemKey)
	if _, err := NewMinter("123", []byte(encoded)); err != nil {
		t.Fatalf("expected base64-encoded PEM to be accepted, got: %v", err)
	}
}

func TestNewMinterFromEnv(t *testing.T) {
	_, pemKey := generateTestKey(t)

	t.Run("missing app ID", func(t *testing.T) {
		t.Setenv(const4ovdb.EnvGitHubAppID, "")
		t.Setenv(const4ovdb.EnvGitHubAppPrivateKey, string(pemKey))
		if _, err := NewMinterFromEnv(); err == nil || !strings.Contains(err.Error(), const4ovdb.EnvGitHubAppID) {
			t.Errorf("expected error mentioning %s, got: %v", const4ovdb.EnvGitHubAppID, err)
		}
	})
	t.Run("missing private key", func(t *testing.T) {
		t.Setenv(const4ovdb.EnvGitHubAppID, "123")
		t.Setenv(const4ovdb.EnvGitHubAppPrivateKey, "")
		if _, err := NewMinterFromEnv(); err == nil || !strings.Contains(err.Error(), const4ovdb.EnvGitHubAppPrivateKey) {
			t.Errorf("expected error mentioning %s, got: %v", const4ovdb.EnvGitHubAppPrivateKey, err)
		}
	})
	t.Run("valid", func(t *testing.T) {
		t.Setenv(const4ovdb.EnvGitHubAppID, "123")
		t.Setenv(const4ovdb.EnvGitHubAppPrivateKey, base64.StdEncoding.EncodeToString(pemKey))
		if _, err := NewMinterFromEnv(); err != nil {
			t.Errorf("expected no error, got: %v", err)
		}
	})
}

func TestAppJWT(t *testing.T) {
	key, pemKey := generateTestKey(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	minter, err := NewMinter("31337", pemKey, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewMinter: %v", err)
	}
	signed, err := minter.AppJWT()
	if err != nil {
		t.Fatalf("AppJWT: %v", err)
	}

	var claims jwt.RegisteredClaims
	parsed, err := jwt.ParseWithClaims(signed, &claims, func(token *jwt.Token) (any, error) {
		if token.Method.Alg() != jwt.SigningMethodRS256.Alg() {
			t.Errorf("expected RS256, got %s", token.Method.Alg())
		}
		return &key.PublicKey, nil
	}, jwt.WithTimeFunc(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("failed to parse JWT: %v", err)
	}
	if !parsed.Valid {
		t.Fatal("expected valid JWT")
	}
	if claims.Issuer != "31337" {
		t.Errorf("expected issuer 31337, got %q", claims.Issuer)
	}
	if got := claims.IssuedAt.Time; !got.Equal(now.Add(-time.Minute)) {
		t.Errorf("expected iat backdated 60s to %v, got %v", now.Add(-time.Minute), got)
	}
	// GitHub requires app JWT expiry <= 10 minutes from now.
	exp := claims.ExpiresAt.Time
	if maxExp := now.Add(10 * time.Minute); exp.After(maxExp) {
		t.Errorf("expected exp <= %v (10 min max per GitHub docs), got %v", maxExp, exp)
	}
	if !exp.After(now) {
		t.Errorf("expected exp in the future, got %v", exp)
	}
}

// newGitHubStub returns a Minter pointed at a stub GitHub API plus a hit counter.
func newGitHubStub(t *testing.T, key []byte, now *time.Time, expiresIn time.Duration, status int) (*Minter, *int) {
	t.Helper()
	hits := new(int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/app/installations/42/access_tokens" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if auth := r.Header.Get("Authorization"); !strings.HasPrefix(auth, "Bearer ") {
			t.Errorf("expected Bearer app JWT, got %q", auth)
		}
		var body installationTokenRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("failed to decode request body: %v", err)
		}
		// Mint-time down-scoping: single repo + contents permission only.
		if len(body.Repositories) != 1 || body.Repositories[0] != "repo1" {
			t.Errorf("expected repositories=[repo1], got %v", body.Repositories)
		}
		if len(body.Permissions) != 1 || body.Permissions["contents"] != "write" {
			t.Errorf("expected permissions={contents:write}, got %v", body.Permissions)
		}
		if status != http.StatusCreated {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"boom"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(installationTokenResponse{
			Token:     "ghs_test_token",
			ExpiresAt: now.Add(expiresIn),
		})
	}))
	t.Cleanup(server.Close)

	minter, err := NewMinter("31337", key,
		WithAPIBaseURL(server.URL),
		WithHTTPClient(server.Client()),
		WithNow(func() time.Time { return *now }),
	)
	if err != nil {
		t.Fatalf("NewMinter: %v", err)
	}
	return minter, hits
}

func TestInstallationToken_mintsAndCaches(t *testing.T) {
	_, pemKey := generateTestKey(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	minter, hits := newGitHubStub(t, pemKey, &now, time.Hour, http.StatusCreated)
	ctx := context.Background()

	token, err := minter.InstallationToken(ctx, 42, "owner1/repo1")
	if err != nil {
		t.Fatalf("InstallationToken: %v", err)
	}
	if token != "ghs_test_token" {
		t.Errorf("unexpected token: %q", token)
	}
	if *hits != 1 {
		t.Fatalf("expected 1 GitHub call, got %d", *hits)
	}

	// Second call within the token lifetime is served from cache.
	if _, err = minter.InstallationToken(ctx, 42, "owner1/repo1"); err != nil {
		t.Fatalf("InstallationToken (cached): %v", err)
	}
	if *hits != 1 {
		t.Errorf("expected cached token (1 call), got %d calls", *hits)
	}

	// 54 minutes later, less than 5 minutes remain: token must be re-minted.
	now = now.Add(56 * time.Minute)
	if _, err = minter.InstallationToken(ctx, 42, "owner1/repo1"); err != nil {
		t.Fatalf("InstallationToken (refresh): %v", err)
	}
	if *hits != 2 {
		t.Errorf("expected refresh (2 calls), got %d calls", *hits)
	}
}

func TestInstallationToken_refreshesWhenLessThan5MinToExpiry(t *testing.T) {
	_, pemKey := generateTestKey(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	// Tokens are minted with only 4 minutes of life: below the 5-minute margin,
	// so every call must hit GitHub.
	minter, hits := newGitHubStub(t, pemKey, &now, 4*time.Minute, http.StatusCreated)
	ctx := context.Background()

	if _, err := minter.InstallationToken(ctx, 42, "owner1/repo1"); err != nil {
		t.Fatalf("InstallationToken: %v", err)
	}
	if _, err := minter.InstallationToken(ctx, 42, "owner1/repo1"); err != nil {
		t.Fatalf("InstallationToken: %v", err)
	}
	if *hits != 2 {
		t.Errorf("expected 2 calls (token always within refresh margin), got %d", *hits)
	}
}

func TestInstallationToken_reMintsWhenRepoChanges(t *testing.T) {
	_, pemKey := generateTestKey(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(installationTokenResponse{Token: "ghs_test_token", ExpiresAt: now.Add(time.Hour)})
	}))
	t.Cleanup(server.Close)
	minter, err := NewMinter("31337", pemKey, WithAPIBaseURL(server.URL), WithHTTPClient(server.Client()), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewMinter: %v", err)
	}
	ctx := context.Background()
	if _, err = minter.InstallationToken(ctx, 42, "owner1/repo1"); err != nil {
		t.Fatal(err)
	}
	// The cached token is down-scoped to repo1 — a different repo must re-mint.
	if _, err = minter.InstallationToken(ctx, 42, "owner1/repo2"); err != nil {
		t.Fatal(err)
	}
	if hits != 2 {
		t.Errorf("expected 2 calls for different repos, got %d", hits)
	}
}

func TestInstallationToken_cacheSeparatesPermissionSets(t *testing.T) {
	_, pemKey := generateTestKey(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		var body installationTokenRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if hits == 1 && len(body.Permissions) != 1 {
			t.Fatalf("first token should be contents-only, got %v", body.Permissions)
		}
		if hits == 2 && (len(body.Permissions) != 3 || body.Permissions["workflows"] != "write") {
			t.Fatalf("second token should carry onboarding permissions, got %v", body.Permissions)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(installationTokenResponse{
			Token: fmt.Sprintf("token-%d", hits), ExpiresAt: now.Add(time.Hour),
		})
	}))
	t.Cleanup(server.Close)
	minter, err := NewMinter("31337", pemKey,
		WithAPIBaseURL(server.URL), WithHTTPClient(server.Client()), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	contentsToken, err := minter.InstallationToken(context.Background(), 42, "owner/repo1")
	if err != nil {
		t.Fatal(err)
	}
	onboardingToken, err := minter.InstallationTokenForPermissions(context.Background(), 42, "owner/repo1", OnboardingPermissions)
	if err != nil {
		t.Fatal(err)
	}
	if contentsToken == onboardingToken || hits != 2 {
		t.Fatalf("permission sets must not share a token: contents=%q onboarding=%q hits=%d", contentsToken, onboardingToken, hits)
	}
	if _, err = minter.InstallationTokenForPermissions(context.Background(), 42, "owner/repo1", OnboardingPermissions); err != nil {
		t.Fatal(err)
	}
	if hits != 2 {
		t.Fatalf("identical permission set should reuse cache, hits=%d", hits)
	}
}

func TestInstallationTokenForPermissions_rejectsInvalidSet(t *testing.T) {
	_, pemKey := generateTestKey(t)
	minter, err := NewMinter("31337", pemKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = minter.InstallationTokenForPermissions(context.Background(), 42, "owner/repo", nil); err == nil {
		t.Fatal("expected empty permissions to fail")
	}
	if _, err = minter.InstallationTokenForPermissions(context.Background(), 42, "owner/repo", InstallationPermissions{"contents": "admin"}); err == nil {
		t.Fatal("expected invalid permission level to fail")
	}
}

func TestInstallationToken_inputValidation(t *testing.T) {
	_, pemKey := generateTestKey(t)
	minter, err := NewMinter("31337", pemKey)
	if err != nil {
		t.Fatalf("NewMinter: %v", err)
	}
	ctx := context.Background()
	if _, err = minter.InstallationToken(ctx, 0, "owner/repo"); err == nil {
		t.Error("expected error for zero installationID")
	}
	if _, err = minter.InstallationToken(ctx, 42, "no-slash"); err == nil {
		t.Error("expected error for repo without owner/name format")
	}
}

func TestInstallationTokenError_IsGrantRevoked(t *testing.T) {
	cases := map[int]bool{
		http.StatusUnauthorized:        true,  // 401 app JWT / installation rejected
		http.StatusForbidden:           true,  // 403 installation suspended
		http.StatusNotFound:            true,  // 404 installation deleted / repo removed
		http.StatusTooManyRequests:     false, // 429 transient
		http.StatusInternalServerError: false, // 5xx transient
		http.StatusBadGateway:          false,
	}
	for status, want := range cases {
		e := &InstallationTokenError{StatusCode: status, InstallationID: 42}
		if got := e.IsGrantRevoked(); got != want {
			t.Errorf("status %d: IsGrantRevoked()=%v, want %v", status, got, want)
		}
	}
	// The error must never carry a token value; its message is status-only + body.
	e := &InstallationTokenError{StatusCode: 401, InstallationID: 42, Body: `{"message":"Bad credentials"}`}
	if !strings.Contains(e.Error(), "401") || !strings.Contains(e.Error(), "Bad credentials") {
		t.Errorf("unexpected error string: %s", e.Error())
	}
}

func TestInstallationToken_gitHubError(t *testing.T) {
	_, pemKey := generateTestKey(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	minter, hits := newGitHubStub(t, pemKey, &now, time.Hour, http.StatusUnauthorized)
	_, err := minter.InstallationToken(context.Background(), 42, "owner1/repo1")
	if err == nil {
		t.Fatal("expected error for 401 from GitHub")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("expected error mentioning status 401, got: %v", err)
	}
	// It must be the typed error carrying the HTTP status for the provider.
	var tokErr *InstallationTokenError
	if !errors.As(err, &tokErr) {
		t.Fatalf("expected *InstallationTokenError, got %T: %v", err, err)
	}
	if tokErr.StatusCode != http.StatusUnauthorized || tokErr.InstallationID != 42 {
		t.Errorf("unexpected typed error: %+v", tokErr)
	}
	if !tokErr.IsGrantRevoked() {
		t.Error("401 should be an authoritative grant-revoked failure")
	}
	if *hits != 1 {
		t.Errorf("expected 1 call, got %d", *hits)
	}
	// Errors must not be cached.
	if _, err = minter.InstallationToken(context.Background(), 42, "owner1/repo1"); err == nil {
		t.Fatal("expected error again")
	}
	if *hits != 2 {
		t.Errorf("expected 2 calls (no error caching), got %d", *hits)
	}
}
