package token4ovdb

import (
	"context"
	"crypto/rsa"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
)

var errTest = errors.New("unavailable")

// replies answers requests by the end of their path: with a status and a body
// after a space, or with a network failure when there is no reply.
type replies map[string]string

func (r replies) RoundTrip(request *http.Request) (*http.Response, error) {
	reply, ok := r[request.URL.Path]
	if !ok {
		return nil, errTest
	}
	status, body, _ := strings.Cut(reply, " ")
	var reader io.Reader = strings.NewReader(body)
	if body == "broken" {
		reader = io.MultiReader(strings.NewReader("{"), brokenReader{})
	}
	code := map[string]int{"200": 200, "201": 201, "404": 404, "500": 500}[status]
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(reader), Request: request}, nil
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errTest }

func TestInstallationTokenFailures(t *testing.T) {
	_, pemKey := generateTestKey(t)
	const path = "/app/installations/42/access_tokens"
	for name, tc := range map[string]struct {
		baseURL string
		replies replies
		want    string
	}{
		"address":       {"http://[", nil, "create"},
		"network":       {"https://api.test", nil, errTest.Error()},
		"broken body":   {"https://api.test", replies{path: "201 broken"}, errTest.Error()},
		"no JSON":       {"https://api.test", replies{path: "201 <html>"}, "parse"},
		"without token": {"https://api.test", replies{path: "201 {}"}, "empty token"},
	} {
		minter, err := NewMinter("1", pemKey, WithAPIBaseURL(tc.baseURL), WithHTTPClient(&http.Client{Transport: tc.replies}))
		if err != nil {
			t.Fatal(err)
		}
		if token, err := minter.InstallationToken(t.Context(), 42, "octo/vault"); err == nil || !strings.Contains(err.Error(), tc.want) || token != "" {
			t.Errorf("%s: token %q, %v", name, token, err)
		}
	}
	minter, err := NewMinter("1", pemKey, WithHTTPClient(&http.Client{Transport: replies{}}))
	if err != nil {
		t.Fatal(err)
	}
	for _, permissions := range []InstallationPermissions{{"": "read"}, {" contents": "read"}, {"contents": "read "}} {
		if _, err = minter.InstallationTokenForPermissions(t.Context(), 42, "octo/vault", permissions); err == nil || errors.Is(err, errTest) {
			t.Errorf("permissions %q: %v", permissions, err)
		}
	}
	minter.privateKey = &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: big.NewInt(3), E: 3}}
	if _, err = minter.InstallationToken(t.Context(), 42, "octo/vault"); err == nil || errors.Is(err, errTest) {
		t.Errorf("a key that cannot sign: %v", err)
	}
}

func TestVerifierFailures(t *testing.T) {
	const exchange, installations, repositories = "/login/oauth/access_token", "/user/installations", "/user/installations/42/repositories"
	const token, installed = `200 {"access_token":"t"}`, `200 {"installations":[{"id":42}]}`
	for name, tc := range map[string]struct {
		replies    replies
		oauth, api string
	}{
		"exchange address":    {oauth: "http://["},
		"exchange":            {},
		"exchange refused":    {replies: replies{exchange: "500 {}"}},
		"exchange no JSON":    {replies: replies{exchange: "200 <html>"}},
		"exchange no token":   {replies: replies{exchange: "200 {}"}},
		"API address":         {replies: replies{exchange: token}, api: "http://["},
		"installations":       {replies: replies{exchange: token}},
		"installations type":  {replies: replies{exchange: token, installations: `200 {"installations":{}}`}},
		"installations none":  {replies: replies{exchange: token, installations: `200 {}`}},
		"repositories":        {replies: replies{exchange: token, installations: installed}},
		"repositories status": {replies: replies{exchange: token, installations: installed, repositories: "404 {}"}},
		"repositories none":   {replies: replies{exchange: token, installations: installed, repositories: "200 {}"}},
	} {
		options := []VerifierOption{WithVerifierHTTPClient(&http.Client{Transport: tc.replies})}
		if tc.oauth != "" {
			options = append(options, WithVerifierOAuthBaseURL(tc.oauth))
		}
		if tc.api != "" {
			options = append(options, WithVerifierAPIBaseURL(tc.api))
		}
		verifier, err := NewInstallationVerifier("id", "secret", options...)
		if err != nil {
			t.Fatal(err)
		}
		if err = verifier.VerifyUserControlsInstallation(t.Context(), "code", 42, "octo/vault"); err == nil {
			t.Errorf("%s: control was verified", name)
		}
		if got, err := verifier.ResolveSinglePrivateRepository(t.Context(), "code"); err == nil {
			t.Errorf("%s: resolved %+v", name, got)
		}
	}
	verifier, err := NewInstallationVerifier("id", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = verifier.ResolveSinglePrivateRepository(t.Context(), " "); err == nil {
		t.Error("a blank code was accepted")
	}
}

// endlessPages is a GitHub that has always one more full page.
type endlessPages struct{ pages int }

func (p *endlessPages) RoundTrip(r *http.Request) (*http.Response, error) {
	body := `{"access_token":"t"}`
	if strings.HasPrefix(r.URL.Path, "/user/") {
		p.pages++
		body = `{"installations":[` + strings.TrimSuffix(strings.Repeat(`{"id":1},`, installationsPerPage), ",") + `]}`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestVerifierStopsPaging(t *testing.T) {
	github := new(endlessPages)
	verifier, err := NewInstallationVerifier("id", "secret", WithVerifierHTTPClient(&http.Client{Transport: github}))
	if err != nil {
		t.Fatal(err)
	}
	if err = verifier.VerifyUserControlsInstallation(t.Context(), "code", 42, ""); !errors.Is(err, ErrInstallationNotControlled) || github.pages != maxInstallationPages {
		t.Errorf("verify = %v after %d pages", err, github.pages)
	}
}

type failingDB struct{ rwFakeDB }

func (*failingDB) Get(context.Context, record.Record) error { return errTest }

type failingTx struct{ rwFakeTx }

func (*failingTx) Get(context.Context, record.Record) error { return errTest }

func (f *failingDB) RunReadwriteTransaction(ctx context.Context, worker dal.RWTxWorker, _ ...dal.TransactionOption) error {
	return worker(ctx, &failingTx{rwFakeTx{db: &f.rwFakeDB}})
}

func TestStorageFailuresOfTheProvider(t *testing.T) {
	db := &failingDB{rwFakeDB{grant: activeGrant()}}
	mockDB(t, db)
	provider := new(Minter).Provider("space1")
	if _, err := provider.Token(t.Context()); !errors.Is(err, errTest) {
		t.Errorf("unreadable grant: %v", err)
	}
	markGrantBroken(t.Context(), db, "space1", "reason")
	if db.grant.Status != dbo4ovdb.GitHubGrantStatusActive {
		t.Errorf("grant became %s", db.grant.Status)
	}
	getSneatDB = func(context.Context) (dal.DB, error) { return nil, errTest }
	if _, err := provider.Token(t.Context()); !errors.Is(err, errTest) {
		t.Errorf("no database: %v", err)
	}
}

// Firestore refuses to store a string that is not valid UTF-8.
func TestLongFailureIsStoredAsValidText(t *testing.T) {
	db := &rwFakeDB{grant: activeGrant()}
	markGrantBroken(t.Context(), db, "space1", "x"+strings.Repeat("é", maxLastFailureLen))
	if got := db.grant.LastFailure; !utf8.ValidString(got) || len(got) != maxLastFailureLen-1 {
		t.Errorf("stored %d bytes, valid: %v", len(got), utf8.ValidString(got))
	}
}

func TestDefaultProvider(t *testing.T) {
	_, pemKey := generateTestKey(t)
	original := defaultMinter
	t.Cleanup(func() { defaultMinter = original })
	defaultMinter = newDefaultMinter
	t.Setenv(const4ovdb.EnvGitHubAppID, "")
	if _, err := Provider("space1"); err == nil {
		t.Error("a provider without an application")
	}
	t.Setenv(const4ovdb.EnvGitHubAppID, "7")
	t.Setenv(const4ovdb.EnvGitHubAppPrivateKey, string(pemKey))
	got, err := Provider("space1")
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := got.(spaceTokenProvider); !ok || p.spaceID != "space1" || p.minter.appID != "7" {
		t.Errorf("provider = %+v", got)
	}
}
