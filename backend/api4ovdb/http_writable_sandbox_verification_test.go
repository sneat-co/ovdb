package api4ovdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/sneatauth"
)

func withRealSandboxRequestVerification(t *testing.T, f *fakeWritableSandbox) {
	t.Helper()
	oldFactory := newWritableSandbox
	oldVerify := verifyRequestAndCreateUserContext
	oldTokenReader := apicore.GetAuthTokenFromHttpRequest
	newWritableSandbox = func(context.Context) (facade4ovdb.WritableSandbox, error) { return f, nil }
	verifyRequestAndCreateUserContext = apicore.VerifyRequestAndCreateUserContext
	apicore.GetAuthTokenFromHttpRequest = func(_ *http.Request, authRequired bool) (*sneatauth.Token, error) {
		if !authRequired {
			t.Fatal("sandbox verification did not require authentication")
		}
		return &sneatauth.Token{UID: "verified_user", Original: firebaseIdentity("password")}, nil
	}
	t.Cleanup(func() {
		newWritableSandbox = oldFactory
		verifyRequestAndCreateUserContext = oldVerify
		apicore.GetAuthTokenFromHttpRequest = oldTokenReader
	})
}

func TestWritableSandboxMethodVerificationUsesActualApicoreBodyLimits(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			options := writableSandboxVerificationOptions(method)
			if !options.AuthenticationRequired() {
				t.Fatal("authentication must remain required")
			}
			if method == http.MethodPost {
				if options.MinimumContentLength() != verify.MinJSONRequestSize || options.MaximumContentLength() != int64(maxWritableSandboxRequestBytes) {
					t.Fatalf("POST limits = %d..%d; want %d..%d", options.MinimumContentLength(), options.MaximumContentLength(), verify.MinJSONRequestSize, maxWritableSandboxRequestBytes)
				}
			} else if options.MinimumContentLength() != 0 || options.MaximumContentLength() != 0 {
				t.Fatalf("%s limits = %d..%d; want no content", method, options.MinimumContentLength(), options.MaximumContentLength())
			}
		})
	}

	oldTokenReader := apicore.GetAuthTokenFromHttpRequest
	apicore.GetAuthTokenFromHttpRequest = func(_ *http.Request, authRequired bool) (*sneatauth.Token, error) {
		if !authRequired {
			t.Fatal("apicore did not require authentication")
		}
		return &sneatauth.Token{UID: "verified_user", Original: firebaseIdentity("password")}, nil
	}
	t.Cleanup(func() { apicore.GetAuthTokenFromHttpRequest = oldTokenReader })
	check := func(method string, body string, wantStatus int) {
		t.Helper()
		req := httptest.NewRequest(method, "/v0/ovdb/sandbox", strings.NewReader(body))
		response := httptest.NewRecorder()
		_, err := apicore.VerifyRequestAndCreateUserContext(response, req, writableSandboxVerificationOptions(method))
		if wantStatus == http.StatusOK && err != nil {
			t.Fatalf("apicore rejected %s body of %d bytes: status=%d err=%v", method, len(body), response.Code, err)
		}
		if wantStatus != http.StatusOK && (err == nil || response.Code != wantStatus) {
			t.Fatalf("apicore accepted/rejected %s body of %d bytes incorrectly: status=%d err=%v", method, len(body), response.Code, err)
		}
	}
	check(http.MethodPost, strings.Repeat("x", maxWritableSandboxRequestBytes), http.StatusOK)
	check(http.MethodPost, strings.Repeat("x", maxWritableSandboxRequestBytes+1), http.StatusBadRequest)
	check(http.MethodGet, "", http.StatusOK)
	check(http.MethodGet, "x", http.StatusBadRequest)
	check(http.MethodDelete, "", http.StatusOK)
	check(http.MethodDelete, "x", http.StatusBadRequest)
}

func TestWritableSandboxRoutesAcceptBoundedJSONWithActualApicoreVerifier(t *testing.T) {
	f := &fakeWritableSandbox{}
	withRealSandboxRequestVerification(t, f)

	cases := []struct {
		name   string
		method string
		path   string
		body   string
		handle http.HandlerFunc
	}{
		{"create", http.MethodPost, "/v0/ovdb/sandbox", `{"requestId":"req_1"}`, httpPostWritableSandbox},
		{"query", http.MethodPost, "/v0/ovdb/sandbox/query", `{"database":"chinook","sql":"SELECT 1","args":[]}`, httpPostWritableSandboxQuery},
		{"get", http.MethodGet, "/v0/ovdb/sandbox", "", httpGetWritableSandbox},
		{"delete", http.MethodDelete, "/v0/ovdb/sandbox", "", httpDeleteWritableSandbox},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			response := httptest.NewRecorder()
			tc.handle(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("route returned %d for %d-byte request: %s", response.Code, len(tc.body), response.Body.String())
			}
		})
	}
}

func TestWritableSandboxReadAndDeleteRoutesRejectBodiesWithActualApicoreVerifier(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
		handle http.HandlerFunc
	}{
		{"get", http.MethodGet, "/v0/ovdb/sandbox", `{"unexpected":true}`, httpGetWritableSandbox},
		{"delete", http.MethodDelete, "/v0/ovdb/sandbox", `{}`, httpDeleteWritableSandbox},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeWritableSandbox{}
			withRealSandboxRequestVerification(t, f)
			request := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			response := httptest.NewRecorder()
			tc.handle(response, request)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("body-bearing %s returned %d: %s", tc.method, response.Code, response.Body.String())
			}
			if f.owner != "" {
				t.Fatalf("body-bearing %s reached sandbox service: %+v", tc.method, f)
			}
		})
	}
}

func TestWritableSandboxOversizedJSONStopsBeforeSandboxService(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   string
		body   string
		handle http.HandlerFunc
	}{
		{"create", "/v0/ovdb/sandbox", `{"requestId":"` + strings.Repeat("a", maxWritableSandboxRequestBytes) + `"}`, httpPostWritableSandbox},
		{"query", "/v0/ovdb/sandbox/query", `{"database":"chinook","sql":"` + strings.Repeat("x", maxWritableSandboxRequestBytes) + `"}`, httpPostWritableSandboxQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeWritableSandbox{}
			withRealSandboxRequestVerification(t, f)
			request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			response := httptest.NewRecorder()
			tc.handle(response, request)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("oversized request returned %d: %s", response.Code, response.Body.String())
			}
			if f.requestID != "" || f.sql != "" || f.owner != "" {
				t.Fatalf("oversized request reached sandbox service: %+v", f)
			}
		})
	}
}

func TestWritableSandboxMalformedJSONStopsBeforeSandboxServiceWithActualApicoreVerifier(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   string
		body   string
		handle http.HandlerFunc
	}{
		{"create", "/v0/ovdb/sandbox", `{"requestId":`, httpPostWritableSandbox},
		{"query", "/v0/ovdb/sandbox/query", `{"database":"chinook","sql":`, httpPostWritableSandboxQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeWritableSandbox{}
			withRealSandboxRequestVerification(t, f)
			request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			response := httptest.NewRecorder()
			tc.handle(response, request)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("malformed request returned %d: %s", response.Code, response.Body.String())
			}
			if f.requestID != "" || f.sql != "" || f.owner != "" {
				t.Fatalf("malformed request reached sandbox service: %+v", f)
			}
		})
	}
}
