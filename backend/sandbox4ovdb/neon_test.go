package sandbox4ovdb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type neonRoundTripper func(*http.Request) (*http.Response, error)

func (f neonRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func neonResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}
}

func TestNeonCreateChildBranchUsesFixedComputeAndDoesNotFormatSecrets(t *testing.T) {
	transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/projects/project-1/branches" || r.Header.Get("Authorization") != "Bearer api-key" {
			t.Fatalf("unexpected API request %s %s", r.Method, r.URL)
		}
		var body struct {
			Endpoints []struct {
				Type    string  `json:"type"`
				Min     float64 `json:"autoscaling_limit_min_cu"`
				Max     float64 `json:"autoscaling_limit_max_cu"`
				Suspend any     `json:"suspend_timeout_seconds"`
			} `json:"endpoints"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Endpoints) != 1 || body.Endpoints[0].Type != "read_write" || body.Endpoints[0].Min != .25 || body.Endpoints[0].Max != .25 || body.Endpoints[0].Suspend != nil {
			t.Fatalf("unexpected endpoint request: %+v", body)
		}
		return neonResponse(r, http.StatusCreated, `{"branch":{"id":"br-123","project_id":"project-1","logical_size":42},"endpoints":[{"id":"ep-123","host":"ep-123.us-east-2.aws.neon.tech"}]}`), nil
	})
	client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	created, err := client.CreateChildBranch(context.Background(), "project-1", "br-source", "demodb-user-123", .25, .25)
	if err != nil {
		t.Fatal(err)
	}
	if created.BranchID != "br-123" || created.EndpointID != "ep-123" || created.LogicalSize != 42 {
		t.Fatalf("created resources=%+v", created)
	}
	connection := NeonConnection{ProjectID: "project-1", BranchID: "br-123", Endpoint: "ep-123.us-east-2.aws.neon.tech", Database: "chinook", Role: "writer", Password: "do-not-print"}
	if strings.Contains(fmt.Sprint(connection), "do-not-print") || strings.Contains(fmt.Sprintf("%#v", connection), "do-not-print") {
		t.Fatal("formatted Neon connection exposed password")
	}
}

func TestNeonCreateChildBranchWaitsForComputeOperation(t *testing.T) {
	var operationPolls int
	transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/projects/project-1/branches":
			return neonResponse(r, http.StatusCreated, `{"branch":{"id":"br-123","project_id":"project-1","logical_size":0},"endpoints":[{"id":"ep-123","host":"ep-123.us-east-2.aws.neon.tech"}],"operations":[{"id":"d8ac46eb-a757-42b1-9907-f78322ee394e","status":"running"}]}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/projects/project-1/operations/d8ac46eb-a757-42b1-9907-f78322ee394e":
			operationPolls++
			if operationPolls != 1 {
				t.Fatalf("operation polled %d times; want one final status read", operationPolls)
			}
			return neonResponse(r, http.StatusOK, `{"operation":{"id":"d8ac46eb-a757-42b1-9907-f78322ee394e","status":"finished"}}`), nil
		default:
			t.Fatalf("unexpected Neon request %s %s", r.Method, r.URL)
			return nil, nil
		}
	})
	client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	client.wait = func(context.Context, time.Duration) error { return nil }
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	created, err := client.CreateChildBranch(ctx, "project-1", "br-source", "demodb-user-123", .25, .25)
	if err != nil {
		t.Fatal(err)
	}
	if created.BranchID != "br-123" || operationPolls != 1 {
		t.Fatalf("created=%+v operationPolls=%d", created, operationPolls)
	}
}

func TestNeonClientDoesNotLeakProviderErrorBody(t *testing.T) {
	transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		return neonResponse(r, http.StatusInternalServerError, `{"connection_uri":"postgres://user:secret@host/db"}`), nil
	})
	client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CreateChildBranch(context.Background(), "project-1", "br-source", "demodb-user-123", .25, .25)
	if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "postgres://") {
		t.Fatalf("provider error exposed sensitive body: %v", err)
	}
}

func TestNeonDeleteBranchWaitsForOperationsAndConfirmsAbsence(t *testing.T) {
	var calls int
	transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v2/projects/project-1/branches/br-123":
			return neonResponse(r, http.StatusOK, `{"branch":{"id":"br-123","project_id":"project-1"},"operations":[{"id":"d8ac46eb-a757-42b1-9907-f78322ee394e","status":"finished"}]}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/projects/project-1/branches/br-123":
			return neonResponse(r, http.StatusNotFound, `{"code":"BRANCH_NOT_FOUND","message":"private branch is absent"}`), nil
		default:
			t.Fatalf("unexpected Neon request %s %s", r.Method, r.URL)
			return nil, nil
		}
	})
	client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	if err = client.DeleteBranch(context.Background(), "project-1", "br-123"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("delete confirmation API calls=%d, want DELETE and absence confirmation", calls)
	}
}

func TestNeonDeleteBranchAcceptsNoContentAndConfirmsAbsence(t *testing.T) {
	transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete && r.URL.Path == "/api/v2/projects/project-1/branches/br-123" {
			return neonResponse(r, http.StatusNoContent, ""), nil
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v2/projects/project-1/branches/br-123" {
			return neonResponse(r, http.StatusNotFound, `{"code":"BRANCH_NOT_FOUND"}`), nil
		}
		t.Fatalf("unexpected Neon request %s %s", r.Method, r.URL)
		return nil, nil
	})
	client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	if err = client.DeleteBranch(context.Background(), "project-1", "br-123"); err != nil {
		t.Fatal(err)
	}
}

func TestNeonResetRolePasswordUsesExactChildAndWaitsWithoutReturningSecret(t *testing.T) {
	var polls int
	transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/projects/project-1/branches/br-child/roles/demo_reader/reset_password":
			return neonResponse(r, http.StatusOK, `{"role":{"branch_id":"br-child","name":"demo_reader","password":"new-secret"},"operations":[{"id":"d8ac46eb-a757-42b1-9907-f78322ee394e","status":"running"}]}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/projects/project-1/operations/d8ac46eb-a757-42b1-9907-f78322ee394e":
			polls++
			return neonResponse(r, http.StatusOK, `{"operation":{"id":"d8ac46eb-a757-42b1-9907-f78322ee394e","status":"finished"}}`), nil
		default:
			t.Fatalf("unexpected Neon request %s %s", r.Method, r.URL)
			return nil, nil
		}
	})
	client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	client.wait = func(context.Context, time.Duration) error { return nil }
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err = client.ResetRolePassword(ctx, "project-1", "br-child", "demo_reader"); err != nil {
		t.Fatal(err)
	}
	if polls != 1 {
		t.Fatalf("reset operation polls=%d, want one", polls)
	}
}

func TestNeonResetRolePasswordRejectsMismatchedBranch(t *testing.T) {
	transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		return neonResponse(r, http.StatusOK, `{"role":{"branch_id":"br-parent","name":"demo_reader","password":"secret"}}`), nil
	})
	client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	if err = client.ResetRolePassword(context.Background(), "project-1", "br-child", "demo_reader"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("mismatched role response error=%v", err)
	}
}

func TestRevealRolePasswordValidatesAndReturnsRequestedRole(t *testing.T) {
	transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/projects/project-1/branches/br-child/roles/neondb_owner/reveal_password" {
			t.Fatalf("unexpected reveal request %s %s", r.Method, r.URL)
		}
		return neonResponse(r, http.StatusOK, `{"password":"temporary-secret"}`), nil
	})
	client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	password, err := client.RevealRolePassword(context.Background(), "project-1", "br-child", "neondb_owner")
	if err != nil || password != "temporary-secret" {
		t.Fatalf("password=%q err=%v", password, err)
	}
	if _, err = client.RevealRolePassword(context.Background(), "invalid/id", "br-child", "neondb_owner"); err == nil {
		t.Fatal("accepted invalid role password request")
	}
}

func TestFindBranchByNameReturnsOnlyExactUniqueMatch(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		found      bool
		wantErr    bool
	}{
		{"match", `{"branches":[{"id":"br-child","project_id":"project-1","name":"demodb-user-1"}]}`, true, false},
		{"no match", `{"branches":[{"id":"br-other","project_id":"project-1","name":"other"}]}`, false, false},
		{"duplicate", `{"branches":[{"id":"br-child","project_id":"project-1","name":"demodb-user-1"},{"id":"br-child-2","project_id":"project-1","name":"demodb-user-1"}]}`, false, true},
		{"wrong project", `{"branches":[{"id":"br-child","project_id":"project-2","name":"demodb-user-1"}]}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v2/projects/project-1/branches" || r.URL.Query().Get("search") != "demodb-user-1" {
					t.Fatalf("unexpected branch search request %s %s", r.Method, r.URL)
				}
				return neonResponse(r, http.StatusOK, tc.body), nil
			})
			client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
			if err != nil {
				t.Fatal(err)
			}
			branch, found, err := client.FindBranchByName(context.Background(), "project-1", "demodb-user-1")
			if (err != nil) != tc.wantErr || found != tc.found {
				t.Fatalf("branch=%+v found=%t err=%v", branch, found, err)
			}
		})
	}
}

func TestNewNeonClientRejectsUnsafeBaseURLsAndMissingCredential(t *testing.T) {
	for _, config := range []NeonConfig{
		{},
		{APIKey: "key", BaseURL: "https://user:password@example.test"},
		{APIKey: "key", BaseURL: "https://example.test?token=secret"},
		{APIKey: "key", BaseURL: "https://example.test/#fragment"},
		{APIKey: "key", BaseURL: "http://example.test"},
		{APIKey: "key", BaseURL: "://bad"},
	} {
		if _, err := NewNeonClient(config); err == nil {
			t.Errorf("accepted unsafe Neon client config: base URL %q", config.BaseURL)
		}
	}
	if _, err := NewNeonClient(NeonConfig{APIKey: "key", BaseURL: "http://127.0.0.1:9999/api/v2"}); err != nil {
		t.Fatalf("rejected loopback test base URL: %v", err)
	}
}

func TestNeonDeleteBranchFailsClosedOnInvalidLockAndOperationResults(t *testing.T) {
	clientFor := func(status int, body string) *NeonClient {
		transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
			return neonResponse(r, status, body), nil
		})
		client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	if err := clientFor(http.StatusOK, `{"branch":{"id":"br-other","project_id":"project-1"}}`).DeleteBranch(context.Background(), "project-1", "br-child"); err == nil {
		t.Fatal("accepted deletion response for a different branch")
	}
	if err := clientFor(http.StatusNotFound, `{"code":"BRANCH_NOT_FOUND"}`).DeleteBranch(context.Background(), "project-1", "br-child"); err != nil {
		t.Fatalf("already-absent branch should be idempotent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := clientFor(http.StatusLocked, `{"code":"PROJECT_LOCKED"}`).DeleteBranch(ctx, "project-1", "br-child"); err == nil {
		t.Fatal("retried project lock with canceled context")
	}
	if err := clientFor(http.StatusOK, `{"branch":{"id":"br-child","project_id":"project-1"},"operations":[{"id":"d8ac46eb-a757-42b1-9907-f78322ee394e","status":"failed"}]}`).DeleteBranch(context.Background(), "project-1", "br-child"); err == nil {
		t.Fatal("accepted failed branch deletion operation")
	}
}

func TestConnectionInfoParsesAndVerifiesNeonURIResponse(t *testing.T) {
	var calls int
	transport := neonRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/projects/project-1/branches/br-123":
			return neonResponse(r, http.StatusOK, `{"branch":{"id":"br-123","project_id":"project-1","name":"demodb-user-1","logical_size":100,"current_state":"ready"}}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/projects/project-1/branches/br-123/endpoints":
			return neonResponse(r, http.StatusOK, `{"endpoints":[{"id":"ep-123","host":"ep-123.us-east-2.aws.neon.tech","type":"read_write"}]}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/projects/project-1/connection_uri":
			if r.URL.Query().Get("branch_id") != "br-123" || r.URL.Query().Get("database_name") != "chinook" || r.URL.Query().Get("role_name") != WriterRoleName || r.URL.Query().Get("pooled") != "false" {
				t.Fatalf("unexpected connection URI query: %v", r.URL.Query())
			}
			return neonResponse(r, http.StatusOK, `{"uri":"postgresql://demodb_writer:p%40ss@ep-123.us-east-2.aws.neon.tech/chinook?sslmode=require"}`), nil
		default:
			t.Fatalf("unexpected Neon request %s %s", r.Method, r.URL)
			return nil, nil
		}
	})
	client, err := NewNeonClient(NeonConfig{APIKey: "api-key", BaseURL: "https://example.test/api/v2", HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := client.ConnectionInfo(context.Background(), "project-1", "br-123", "chinook", WriterRoleName)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 3 || connection.ProjectID != "project-1" || connection.BranchID != "br-123" || connection.Endpoint != "ep-123.us-east-2.aws.neon.tech" || connection.Database != "chinook" || connection.Role != WriterRoleName || connection.Password != "p@ss" {
		t.Fatalf("connection metadata=%+v calls=%d", connection, calls)
	}
	if strings.Contains(fmt.Sprint(connection), "p@ss") || strings.Contains(fmt.Sprintf("%#v", connection), "p@ss") {
		t.Fatal("formatted Neon connection exposed password")
	}
}
