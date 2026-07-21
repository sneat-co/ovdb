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
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/facade"
)

// mockVerify replaces the auth verification seams with ones that skip real
// Firebase auth and return a fixed user context. Restores via t.Cleanup.
func mockVerify(t *testing.T) {
	t.Helper()
	originalBody := verifyAuthenticatedRequestAndDecodeBody
	originalCtx := verifyRequestAndCreateUserContext
	t.Cleanup(func() {
		verifyAuthenticatedRequestAndDecodeBody = originalBody
		verifyRequestAndCreateUserContext = originalCtx
	})
	verifyAuthenticatedRequestAndDecodeBody = func(w http.ResponseWriter, r *http.Request, options verify.RequestOptions, request facade.Request) (facade.ContextWithUser, error) {
		if err := json.NewDecoder(r.Body).Decode(request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return nil, err
		}
		return facade.NewContextWithUserID(r.Context(), "user1"), nil
	}
	verifyRequestAndCreateUserContext = func(w http.ResponseWriter, r *http.Request, options verify.RequestOptions) (facade.ContextWithUser, error) {
		return facade.NewContextWithUserID(r.Context(), "user1"), nil
	}
}

func grantResponse() facade4ovdb.GitHubGrantResponse {
	grant := &dbo4ovdb.GitHubGrantDbo{
		InstallationID: 42,
		Repo:           "owner/repo",
		Branch:         "main",
		Status:         dbo4ovdb.GitHubGrantStatusActive,
	}
	grant.CreatedAt = time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	grant.CreatedBy = "user1"
	return facade4ovdb.GitHubGrantResponse{Grant: grant}
}

func TestHttpPostSetGitHubGrant(t *testing.T) {
	mockVerify(t)
	original := setGitHubGrant
	t.Cleanup(func() { setGitHubGrant = original })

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
			var gotRequest facade4ovdb.SetGitHubGrantRequest
			setGitHubGrant = func(ctx facade.ContextWithUser, request facade4ovdb.SetGitHubGrantRequest) (facade4ovdb.GitHubGrantResponse, error) {
				gotRequest = request
				if tt.mockError != nil {
					return facade4ovdb.GitHubGrantResponse{}, tt.mockError
				}
				return grantResponse(), nil
			}
			body, _ := json.Marshal(facade4ovdb.SetGitHubGrantRequest{
				SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: "space1"},
				InstallationID: 42,
				Repo:           "owner/repo",
			})
			req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/set_github_grant", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			httpPostSetGitHubGrant(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("expected status %d, got %d: %s", tt.expectedStatus, w.Code, w.Body.String())
			}
			if gotRequest.SpaceID != "space1" || gotRequest.InstallationID != 42 || gotRequest.Repo != "owner/repo" {
				t.Errorf("facade got unexpected request: %+v", gotRequest)
			}
			if tt.mockError == nil {
				var response facade4ovdb.GitHubGrantResponse
				if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
					t.Fatalf("failed to decode response: %v", err)
				}
				if response.Grant == nil || response.Grant.InstallationID != 42 {
					t.Errorf("unexpected response: %+v", response)
				}
			}
		})
	}
}

func TestHttpGetGitHubGrant(t *testing.T) {
	mockVerify(t)
	original := getGitHubGrant
	t.Cleanup(func() { getGitHubGrant = original })

	t.Run("success", func(t *testing.T) {
		var gotRequest dto4spaceus.SpaceRequest
		getGitHubGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.GitHubGrantResponse, error) {
			gotRequest = request
			return grantResponse(), nil
		}
		req := httptest.NewRequest(http.MethodGet, "/v0/ovdb/github_grant?spaceID=space1", nil)
		w := httptest.NewRecorder()

		httpGetGitHubGrant(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", w.Code, w.Body.String())
		}
		if gotRequest.SpaceID != "space1" {
			t.Errorf("expected spaceID from query string, got %q", gotRequest.SpaceID)
		}
		var response facade4ovdb.GitHubGrantResponse
		if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if response.Grant == nil || response.Grant.Repo != "owner/repo" {
			t.Errorf("unexpected response: %+v", response)
		}
	})

	t.Run("nil grant", func(t *testing.T) {
		getGitHubGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.GitHubGrantResponse, error) {
			return facade4ovdb.GitHubGrantResponse{}, nil
		}
		req := httptest.NewRequest(http.MethodGet, "/v0/ovdb/github_grant?spaceID=space1", nil)
		w := httptest.NewRecorder()
		httpGetGitHubGrant(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d", w.Code)
		}
		var response facade4ovdb.GitHubGrantResponse
		if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if response.Grant != nil {
			t.Errorf("expected nil grant, got: %+v", response.Grant)
		}
	})

	t.Run("facade error", func(t *testing.T) {
		getGitHubGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.GitHubGrantResponse, error) {
			return facade4ovdb.GitHubGrantResponse{}, errors.New("some error")
		}
		req := httptest.NewRequest(http.MethodGet, "/v0/ovdb/github_grant?spaceID=space1", nil)
		w := httptest.NewRecorder()
		httpGetGitHubGrant(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("expected status 500, got %d", w.Code)
		}
	})
}

func TestHttpPostRevokeGitHubGrant(t *testing.T) {
	mockVerify(t)
	original := revokeGitHubGrant
	t.Cleanup(func() { revokeGitHubGrant = original })

	t.Run("success", func(t *testing.T) {
		var gotRequest dto4spaceus.SpaceRequest
		revokeGitHubGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.GitHubGrantResponse, error) {
			gotRequest = request
			response := grantResponse()
			response.Grant.Status = dbo4ovdb.GitHubGrantStatusRevoked
			return response, nil
		}
		body, _ := json.Marshal(dto4spaceus.SpaceRequest{SpaceID: "space1"})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/revoke_github_grant", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		httpPostRevokeGitHubGrant(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", w.Code, w.Body.String())
		}
		if gotRequest.SpaceID != "space1" {
			t.Errorf("facade got unexpected request: %+v", gotRequest)
		}
		var response facade4ovdb.GitHubGrantResponse
		if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if response.Grant == nil || response.Grant.Status != dbo4ovdb.GitHubGrantStatusRevoked {
			t.Errorf("unexpected response: %+v", response)
		}
	})

	t.Run("facade error", func(t *testing.T) {
		revokeGitHubGrant = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.GitHubGrantResponse, error) {
			return facade4ovdb.GitHubGrantResponse{}, errors.New("some error")
		}
		body, _ := json.Marshal(dto4spaceus.SpaceRequest{SpaceID: "space1"})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/revoke_github_grant", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		httpPostRevokeGitHubGrant(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("expected status 500, got %d", w.Code)
		}
	})
}
