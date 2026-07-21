package api4ovdb

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/ovdb/backend/migrate2ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
)

func TestHttpPostMigrateToGitHub(t *testing.T) {
	mockVerify(t)
	original := migrateToGitHub
	t.Cleanup(func() { migrateToGitHub = original })

	tests := []struct {
		name           string
		mockError      error
		expectedStatus int
	}{
		{"success", nil, http.StatusOK},
		{"facade error", errors.New("boom"), http.StatusInternalServerError},
		{"unauthorized", facade.ErrUnauthorized, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotRequest facade4ovdb.MigrateToGitHubRequest
			migrateToGitHub = func(ctx facade.ContextWithUser, request facade4ovdb.MigrateToGitHubRequest) (facade4ovdb.MigrateToGitHubResponse, error) {
				gotRequest = request
				if tt.mockError != nil {
					return facade4ovdb.MigrateToGitHubResponse{}, tt.mockError
				}
				return facade4ovdb.MigrateToGitHubResponse{
					Result: migrate2ovdb.MigrateResult{SpaceID: "space1", FilesWritten: 3, CommitSHA: "sha1"},
				}, nil
			}
			body, _ := json.Marshal(facade4ovdb.MigrateToGitHubRequest{
				SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: "space1"},
				DryRun:       true,
			})
			req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/migrate_to_github", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			httpPostMigrateToGitHub(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("expected status %d, got %d: %s", tt.expectedStatus, w.Code, w.Body.String())
			}
			if gotRequest.SpaceID != "space1" || !gotRequest.DryRun {
				t.Errorf("facade got unexpected request: %+v", gotRequest)
			}
			if tt.mockError == nil {
				var response facade4ovdb.MigrateToGitHubResponse
				if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
					t.Fatalf("failed to decode response: %v", err)
				}
				if response.Result.CommitSHA != "sha1" {
					t.Errorf("unexpected response: %+v", response)
				}
			}
		})
	}
}

func TestHttpPostVerifyGitHub(t *testing.T) {
	mockVerify(t)
	original := verifyGitHub
	t.Cleanup(func() { verifyGitHub = original })

	t.Run("success", func(t *testing.T) {
		var gotRequest dto4spaceus.SpaceRequest
		verifyGitHub = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.VerifyGitHubResponse, error) {
			gotRequest = request
			return facade4ovdb.VerifyGitHubResponse{
				Result: migrate2ovdb.VerifyResult{
					SpaceID:     "space1",
					InSync:      false,
					Divergences: []migrate2ovdb.Divergence{{Path: "spaces/space1/listus/lists/l1.yaml", Kind: migrate2ovdb.DivergenceMissingInGitHub, RecoveryAction: migrate2ovdb.RecoveryDeleteFromFirestore}},
				},
			}, nil
		}
		body, _ := json.Marshal(dto4spaceus.SpaceRequest{SpaceID: "space1"})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/verify_github", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		httpPostVerifyGitHub(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", w.Code, w.Body.String())
		}
		if gotRequest.SpaceID != "space1" {
			t.Errorf("facade got unexpected request: %+v", gotRequest)
		}
		var response facade4ovdb.VerifyGitHubResponse
		if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if len(response.Result.Divergences) != 1 {
			t.Errorf("unexpected response: %+v", response)
		}
	})

	t.Run("facade error", func(t *testing.T) {
		verifyGitHub = func(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (facade4ovdb.VerifyGitHubResponse, error) {
			return facade4ovdb.VerifyGitHubResponse{}, errors.New("boom")
		}
		body, _ := json.Marshal(dto4spaceus.SpaceRequest{SpaceID: "space1"})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/verify_github", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		httpPostVerifyGitHub(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("expected status 500, got %d", w.Code)
		}
	})
}
