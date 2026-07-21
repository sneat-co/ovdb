package api4ovdb

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
)

func serverGrantResponse() facade4ovdb.ServerGrantResponse {
	g := &dbo4ovdb.ServerGrantDbo{
		HostURL:    "http://127.0.0.1:6832",
		DatabaseID: "mydb",
		Status:     dbo4ovdb.GrantStatusActive,
	}
	g.CreatedAt = time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	g.CreatedBy = "user1"
	return facade4ovdb.ServerGrantResponse{Grant: g}
}

func TestHttpPostSetServerGrant(t *testing.T) {
	mockVerify(t)
	original := setServerGrant
	t.Cleanup(func() { setServerGrant = original })

	tests := []struct {
		name           string
		mockError      error
		expectedStatus int
	}{
		{"success", nil, http.StatusOK},
		{"facade error", errors.New("some error"), http.StatusInternalServerError},
		{"unauthorized", facade.ErrUnauthorized, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotRequest facade4ovdb.SetServerGrantRequest
			setServerGrant = func(ctx facade.ContextWithUser, request facade4ovdb.SetServerGrantRequest) (facade4ovdb.ServerGrantResponse, error) {
				gotRequest = request
				if tt.mockError != nil {
					return facade4ovdb.ServerGrantResponse{}, tt.mockError
				}
				return serverGrantResponse(), nil
			}
			body, _ := json.Marshal(facade4ovdb.SetServerGrantRequest{
				SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: "space1"},
				HostURL:      "http://127.0.0.1:6832",
				DatabaseID:   "mydb",
			})
			req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/set_server_grant", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			httpPostSetServerGrant(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("expected status %d, got %d: %s", tt.expectedStatus, w.Code, w.Body.String())
			}
			if tt.mockError == nil {
				if gotRequest.SpaceID != "space1" || gotRequest.HostURL != "http://127.0.0.1:6832" {
					t.Errorf("facade got unexpected request: %+v", gotRequest)
				}
				var response facade4ovdb.ServerGrantResponse
				if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
					t.Fatalf("failed to decode response: %v", err)
				}
				if response.Grant == nil || response.Grant.DatabaseID != "mydb" {
					t.Errorf("unexpected response: %+v", response)
				}
			}
		})
	}
}

func TestHttpGetServerGrant(t *testing.T) {
	mockVerify(t)
	original := getServerGrant
	t.Cleanup(func() { getServerGrant = original })

	t.Run("success", func(t *testing.T) {
		var gotRequest dto4spaceus.SpaceRequest
		getServerGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.ServerGrantResponse, error) {
			gotRequest = request
			return serverGrantResponse(), nil
		}
		req := httptest.NewRequest(http.MethodGet, "/v0/ovdb/server_grant?spaceID=space1", nil)
		w := httptest.NewRecorder()

		httpGetServerGrant(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", w.Code, w.Body.String())
		}
		if gotRequest.SpaceID != "space1" {
			t.Errorf("expected spaceID from query string, got %q", gotRequest.SpaceID)
		}
		var response facade4ovdb.ServerGrantResponse
		if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if response.Grant == nil || response.Grant.HostURL != "http://127.0.0.1:6832" {
			t.Errorf("unexpected response: %+v", response)
		}
	})

	t.Run("nil grant", func(t *testing.T) {
		getServerGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.ServerGrantResponse, error) {
			return facade4ovdb.ServerGrantResponse{}, nil
		}
		req := httptest.NewRequest(http.MethodGet, "/v0/ovdb/server_grant?spaceID=space1", nil)
		w := httptest.NewRecorder()
		httpGetServerGrant(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d", w.Code)
		}
		var response facade4ovdb.ServerGrantResponse
		if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if response.Grant != nil {
			t.Errorf("expected nil grant, got: %+v", response.Grant)
		}
	})

	t.Run("facade error", func(t *testing.T) {
		getServerGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.ServerGrantResponse, error) {
			return facade4ovdb.ServerGrantResponse{}, errors.New("some error")
		}
		req := httptest.NewRequest(http.MethodGet, "/v0/ovdb/server_grant?spaceID=space1", nil)
		w := httptest.NewRecorder()
		httpGetServerGrant(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("expected status 500, got %d", w.Code)
		}
	})
}

func TestHttpPostRevokeServerGrant(t *testing.T) {
	mockVerify(t)
	original := revokeServerGrant
	t.Cleanup(func() { revokeServerGrant = original })

	t.Run("success", func(t *testing.T) {
		var gotRequest dto4spaceus.SpaceRequest
		revokeServerGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.ServerGrantResponse, error) {
			gotRequest = request
			resp := serverGrantResponse()
			resp.Grant.Status = dbo4ovdb.GrantStatusRevoked
			return resp, nil
		}
		body, _ := json.Marshal(dto4spaceus.SpaceRequest{SpaceID: "space1"})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/revoke_server_grant", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		httpPostRevokeServerGrant(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", w.Code, w.Body.String())
		}
		if gotRequest.SpaceID != "space1" {
			t.Errorf("facade got unexpected request: %+v", gotRequest)
		}
		var response facade4ovdb.ServerGrantResponse
		if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if response.Grant == nil || response.Grant.Status != dbo4ovdb.GrantStatusRevoked {
			t.Errorf("unexpected response: %+v", response)
		}
	})

	t.Run("facade error", func(t *testing.T) {
		revokeServerGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.ServerGrantResponse, error) {
			return facade4ovdb.ServerGrantResponse{}, errors.New("some error")
		}
		body, _ := json.Marshal(dto4spaceus.SpaceRequest{SpaceID: "space1"})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/revoke_server_grant", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		httpPostRevokeServerGrant(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("expected status 500, got %d", w.Code)
		}
	})
}
