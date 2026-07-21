package api4ovdb

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

func TestHttpPostSetUserCredentials(t *testing.T) {
	mockVerify(t)
	original := setUserOvdbCredentials
	t.Cleanup(func() { setUserOvdbCredentials = original })

	t.Run("success", func(t *testing.T) {
		var gotRequest facade4ovdb.SetUserOvdbCredentialsRequest
		setUserOvdbCredentials = func(ctx facade.ContextWithUser, request facade4ovdb.SetUserOvdbCredentialsRequest) error {
			gotRequest = request
			return nil
		}
		body, _ := json.Marshal(facade4ovdb.SetUserOvdbCredentialsRequest{
			SpaceID: coretypes.SpaceID("space1"),
			Token:   "secret",
		})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/set_user_credentials", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		httpPostSetUserCredentials(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", w.Code, w.Body.String())
		}
		if gotRequest.SpaceID != "space1" || gotRequest.Token != "secret" {
			t.Errorf("facade got unexpected request: %+v", gotRequest)
		}
		// Token must NOT appear in the response body.
		if bytes.Contains(w.Body.Bytes(), []byte("secret")) {
			t.Errorf("token must not appear in response body: %s", w.Body.String())
		}
	})

	t.Run("facade error", func(t *testing.T) {
		setUserOvdbCredentials = func(ctx facade.ContextWithUser, request facade4ovdb.SetUserOvdbCredentialsRequest) error {
			return errors.New("some error")
		}
		body, _ := json.Marshal(facade4ovdb.SetUserOvdbCredentialsRequest{
			SpaceID: "space1",
			Token:   "tok",
		})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/set_user_credentials", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		httpPostSetUserCredentials(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("expected status 500, got %d", w.Code)
		}
	})

	t.Run("unauthorized", func(t *testing.T) {
		setUserOvdbCredentials = func(ctx facade.ContextWithUser, request facade4ovdb.SetUserOvdbCredentialsRequest) error {
			return facade.ErrUnauthorized
		}
		body, _ := json.Marshal(facade4ovdb.SetUserOvdbCredentialsRequest{
			SpaceID: "space1",
			Token:   "tok",
		})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/set_user_credentials", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		httpPostSetUserCredentials(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401, got %d", w.Code)
		}
	})
}

func TestHttpPostDeleteUserCredentials(t *testing.T) {
	mockVerify(t)
	original := deleteUserOvdbCredentials
	t.Cleanup(func() { deleteUserOvdbCredentials = original })

	t.Run("success", func(t *testing.T) {
		var gotRequest facade4ovdb.DeleteUserOvdbCredentialsRequest
		deleteUserOvdbCredentials = func(ctx facade.ContextWithUser, request facade4ovdb.DeleteUserOvdbCredentialsRequest) error {
			gotRequest = request
			return nil
		}
		body, _ := json.Marshal(facade4ovdb.DeleteUserOvdbCredentialsRequest{SpaceID: "space1"})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/delete_user_credentials", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		httpPostDeleteUserCredentials(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", w.Code, w.Body.String())
		}
		if gotRequest.SpaceID != "space1" {
			t.Errorf("facade got unexpected request: %+v", gotRequest)
		}
	})

	t.Run("facade error", func(t *testing.T) {
		deleteUserOvdbCredentials = func(ctx facade.ContextWithUser, request facade4ovdb.DeleteUserOvdbCredentialsRequest) error {
			return errors.New("some error")
		}
		body, _ := json.Marshal(facade4ovdb.DeleteUserOvdbCredentialsRequest{SpaceID: "space1"})
		req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/delete_user_credentials", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		httpPostDeleteUserCredentials(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("expected status 500, got %d", w.Code)
		}
	})
}
