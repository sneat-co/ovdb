package token4ovdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
)

// rwFakeDB is a fake dal.DB that both serves the grant on Get (like fakeDB) and
// supports a read-write transaction over a single in-memory grant, so the
// provider's best-effort markGrantBroken path can be exercised. The final grant
// state is observable via the embedded grant.
type rwFakeDB struct {
	dal.DB
	grant dbo4ovdb.GitHubGrantDbo
	txRan bool
}

func (f *rwFakeDB) Get(_ context.Context, r record.Record) error {
	r.SetError(nil)
	*(r.Data().(*dbo4ovdb.GitHubGrantDbo)) = f.grant
	return nil
}

func (f *rwFakeDB) RunReadwriteTransaction(ctx context.Context, worker dal.RWTxWorker, _ ...dal.TransactionOption) error {
	f.txRan = true
	return worker(ctx, &rwFakeTx{db: f})
}

// rwFakeTx reads and writes the single grant held by rwFakeDB.
type rwFakeTx struct {
	dal.ReadwriteTransaction
	db *rwFakeDB
}

func (t *rwFakeTx) Get(_ context.Context, r record.Record) error {
	r.SetError(nil)
	*(r.Data().(*dbo4ovdb.GitHubGrantDbo)) = t.db.grant
	return nil
}

func (t *rwFakeTx) Set(_ context.Context, r record.Record) error {
	t.db.grant = *(r.Data().(*dbo4ovdb.GitHubGrantDbo))
	return nil
}

// minterForStatus builds a Minter whose GitHub stub always returns the given status.
func minterForStatus(t *testing.T, status int) *Minter {
	t.Helper()
	_, pemKey := generateTestKey(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"boom"}`))
	}))
	t.Cleanup(server.Close)
	minter, err := NewMinter("31337", pemKey, WithAPIBaseURL(server.URL), WithHTTPClient(server.Client()), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewMinter: %v", err)
	}
	return minter
}

func TestProvider_Token_marksGrantBrokenOnAuthFailure(t *testing.T) {
	db := &rwFakeDB{grant: activeGrant()}
	mockDB(t, db)
	minter := minterForStatus(t, http.StatusNotFound) // 404 = installation deleted / repo removed

	_, err := minter.Provider("space1").Token(context.Background())
	if err == nil {
		t.Fatal("expected error when GitHub rejects the mint")
	}
	if !db.txRan {
		t.Fatal("expected a best-effort write to mark the grant broken")
	}
	if db.grant.Status != dbo4ovdb.GitHubGrantStatusBroken {
		t.Errorf("expected grant status broken, got %q", db.grant.Status)
	}
	if db.grant.LastFailure == "" {
		t.Error("expected LastFailure to be set on the broken grant")
	}
	if strings.Contains(db.grant.LastFailure, "ghs_") {
		t.Error("LastFailure must never contain a token value")
	}
}

func TestProvider_Token_doesNotBreakGrantOnTransientError(t *testing.T) {
	db := &rwFakeDB{grant: activeGrant()}
	mockDB(t, db)
	minter := minterForStatus(t, http.StatusInternalServerError) // 5xx = transient

	if _, err := minter.Provider("space1").Token(context.Background()); err == nil {
		t.Fatal("expected error on 500 from GitHub")
	}
	if db.txRan {
		t.Error("a transient (5xx) error must NOT flip the grant to broken")
	}
	if db.grant.Status != dbo4ovdb.GitHubGrantStatusActive {
		t.Errorf("expected grant to stay active on transient error, got %q", db.grant.Status)
	}
}

func TestProvider_Token_doesNotBreakGrantOnRateLimit403(t *testing.T) {
	db := &rwFakeDB{grant: activeGrant()}
	mockDB(t, db)
	_, pemKey := generateTestKey(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Retry-After", "60")
			rec.WriteHeader(http.StatusForbidden)
			_, _ = rec.WriteString(`{"message":"You have exceeded a secondary rate limit"}`)
			resp := rec.Result()
			resp.Request = r
			return resp, nil
		}),
	}
	minter, err := NewMinter("31337", pemKey, WithAPIBaseURL("https://api.github.test"), WithHTTPClient(client), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := minter.Provider("space1").Token(context.Background()); err == nil {
		t.Fatal("expected error on 403 rate limit")
	}
	if db.txRan {
		t.Error("a 403 rate limit while minting a token must NOT flip the grant to broken")
	}
	if db.grant.Status != dbo4ovdb.GitHubGrantStatusActive {
		t.Errorf("expected grant to stay active, got %q", db.grant.Status)
	}
}

func TestMarkGrantBroken_leavesRevokedGrantUntouched(t *testing.T) {
	revoked := activeGrant()
	revoked.Status = dbo4ovdb.GitHubGrantStatusRevoked
	db := &rwFakeDB{grant: revoked}
	markGrantBroken(context.Background(), db, "space1", "some failure")
	if db.grant.Status != dbo4ovdb.GitHubGrantStatusRevoked {
		t.Errorf("markGrantBroken must not clobber a revoked grant, got %q", db.grant.Status)
	}
}

func TestMarkGrantBroken_nilDBNoPanic(t *testing.T) {
	markGrantBroken(context.Background(), nil, "space1", "reason") // must not panic
}

// fakeDB implements dal.DB by embedding the interface (unused methods panic)
// and overriding Get to return a fixed GitHub grant.
type fakeDB struct {
	dal.DB
	grantExists bool
	grantData   dbo4ovdb.GitHubGrantDbo
}

func (f fakeDB) Get(_ context.Context, r record.Record) error {
	if !f.grantExists {
		r.SetError(record.ErrRecordNotFound)
		return record.ErrRecordNotFound
	}
	r.SetError(nil)
	*(r.Data().(*dbo4ovdb.GitHubGrantDbo)) = f.grantData
	return nil
}

func mockDB(t *testing.T, db dal.DB) {
	t.Helper()
	original := getSneatDB
	t.Cleanup(func() { getSneatDB = original })
	getSneatDB = func(_ context.Context) (dal.DB, error) { return db, nil }
}

func activeGrant() dbo4ovdb.GitHubGrantDbo {
	var grant dbo4ovdb.GitHubGrantDbo
	grant.InstallationID = 42
	grant.Repo = "owner1/repo1"
	grant.Branch = "main"
	grant.Status = dbo4ovdb.GitHubGrantStatusActive
	return grant
}

func TestProvider_Token(t *testing.T) {
	_, pemKey := generateTestKey(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations/42/access_tokens" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(installationTokenResponse{Token: "ghs_provider_token", ExpiresAt: now.Add(time.Hour)})
	}))
	t.Cleanup(server.Close)
	minter, err := NewMinter("31337", pemKey, WithAPIBaseURL(server.URL), WithHTTPClient(server.Client()), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewMinter: %v", err)
	}

	t.Run("active grant mints token", func(t *testing.T) {
		mockDB(t, fakeDB{grantExists: true, grantData: activeGrant()})
		token, err := minter.Provider("space1").Token(context.Background())
		if err != nil {
			t.Fatalf("Token: %v", err)
		}
		if token != "ghs_provider_token" {
			t.Errorf("unexpected token: %q", token)
		}
	})

	t.Run("no grant", func(t *testing.T) {
		mockDB(t, fakeDB{grantExists: false})
		_, err := minter.Provider("space1").Token(context.Background())
		if err == nil || !strings.Contains(err.Error(), "no OVDB GitHub grant") {
			t.Fatalf("expected 'no OVDB GitHub grant' error, got: %v", err)
		}
	})

	t.Run("revoked grant", func(t *testing.T) {
		grant := activeGrant()
		grant.Status = dbo4ovdb.GitHubGrantStatusRevoked
		mockDB(t, fakeDB{grantExists: true, grantData: grant})
		_, err := minter.Provider("space1").Token(context.Background())
		if err == nil || !strings.Contains(err.Error(), "not active") {
			t.Fatalf("expected 'not active' error, got: %v", err)
		}
	})
}
