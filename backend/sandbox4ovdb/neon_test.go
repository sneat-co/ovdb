package sandbox4ovdb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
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
		return neonResponse(r, http.StatusCreated, `{"branch":{"id":"br-123","project_id":"project-1","logical_size":42},"endpoints":[{"id":"ep-123","host":"ep.example"}]}`), nil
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
	connection := NeonConnection{ProjectID: "project-1", BranchID: "br-123", Endpoint: "ep.example", Database: "chinook", Role: "writer", Password: "do-not-print"}
	if strings.Contains(fmt.Sprint(connection), "do-not-print") || strings.Contains(fmt.Sprintf("%#v", connection), "do-not-print") {
		t.Fatal("formatted Neon connection exposed password")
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
