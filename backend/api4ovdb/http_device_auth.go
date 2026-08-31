// Copyright 2026 Sneat
package api4ovdb

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
)

const maxDeviceAuthRequestBytes = 16 * 1024

const deviceAuthProxySecretHeader = "X-OVDB-Proxy-Secret"

type deviceAuthService interface {
	Start(ctx context.Context, clientID string, requestedScopes []string) (deviceauth4ovdb.StartResponse, error)
	Preview(ctx context.Context, rawUserCode string) (deviceauth4ovdb.PreviewResponse, error)
	Decide(ctx context.Context, rawUserCode, userID string, decision deviceauth4ovdb.Decision) error
	Exchange(ctx context.Context, clientID, deviceCode string) (deviceauth4ovdb.TokenResponse, deviceauth4ovdb.ExchangeOutcome, error)
	Authenticate(ctx context.Context, rawToken string) (deviceauth4ovdb.UserInfoResponse, error)
	Revoke(ctx context.Context, rawToken string) error
}

var newDeviceAuthService = func(ctx context.Context) (deviceAuthService, error) {
	return facade4ovdb.NewDeviceAuthService(ctx)
}

type deviceAuthorizationDecisionRequest struct {
	UserCode string                   `json:"user_code"`
	Decision deviceauth4ovdb.Decision `json:"decision"`
}

func (r deviceAuthorizationDecisionRequest) Validate() error {
	if strings.TrimSpace(r.UserCode) == "" {
		return errors.New("user_code is required")
	}
	if r.Decision != deviceauth4ovdb.DecisionApprove && r.Decision != deviceauth4ovdb.DecisionDeny {
		return errors.New("decision must be approve or deny")
	}
	return nil
}

func httpPostDeviceAuthorizationCode(w http.ResponseWriter, r *http.Request) {
	if !requireDeviceAuthProxy(w, r) {
		return
	}
	form, err := readDeviceAuthForm(w, r)
	if err != nil {
		writeOAuthError(w, "invalid_request", err.Error(), http.StatusBadRequest)
		return
	}
	if form.Get("client_id") == "" {
		writeOAuthError(w, "invalid_request", "client_id is required", http.StatusBadRequest)
		return
	}
	service, err := newDeviceAuthService(r.Context())
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Device authorization is not configured.", http.StatusServiceUnavailable)
		return
	}
	response, err := service.Start(r.Context(), form.Get("client_id"), strings.Fields(form.Get("scope")))
	switch {
	case errors.Is(err, deviceauth4ovdb.ErrInvalidClient):
		writeOAuthError(w, "invalid_client", "unknown OAuth client", http.StatusUnauthorized)
	case errors.Is(err, deviceauth4ovdb.ErrInvalidScope):
		writeOAuthError(w, "invalid_scope", "the requested scope is not registered for this client", http.StatusBadRequest)
	case err != nil:
		writeOAuthError(w, "temporarily_unavailable", "Device authorization could not be started.", http.StatusServiceUnavailable)
	default:
		writeDeviceAuthJSON(w, http.StatusOK, response)
	}
}

func httpGetDeviceAuthorizationPreview(w http.ResponseWriter, r *http.Request) {
	if !requireDeviceAuthProxy(w, r) {
		return
	}
	service, err := newDeviceAuthService(r.Context())
	if err != nil {
		writeDeviceAuthJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Device authorization is not configured."})
		return
	}
	response, err := service.Preview(r.Context(), r.URL.Query().Get("user_code"))
	switch {
	case errors.Is(err, deviceauth4ovdb.ErrAuthorizationNotFound):
		writeDeviceAuthJSON(w, http.StatusNotFound, map[string]string{"error": "That device code is not valid."})
	case errors.Is(err, deviceauth4ovdb.ErrAuthorizationExpired):
		writeDeviceAuthJSON(w, http.StatusGone, map[string]string{"error": "That device code has expired."})
	case errors.Is(err, deviceauth4ovdb.ErrAuthorizationDecided):
		writeDeviceAuthJSON(w, http.StatusConflict, map[string]string{"error": "That device code has already been used."})
	case err != nil:
		writeDeviceAuthJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "That device code could not be checked."})
	default:
		writeDeviceAuthJSON(w, http.StatusOK, response)
	}
}

func httpPostDeviceAuthorizationDecision(w http.ResponseWriter, r *http.Request) {
	if !requireDeviceAuthProxy(w, r) {
		return
	}
	var request deviceAuthorizationDecisionRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &request)
	if err != nil {
		return
	}
	service, err := newDeviceAuthService(ctx)
	if err != nil {
		writeDeviceAuthJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Device authorization is not configured."})
		return
	}
	err = service.Decide(ctx, request.UserCode, ctx.User().GetUserID(), request.Decision)
	switch {
	case errors.Is(err, deviceauth4ovdb.ErrAuthorizationNotFound):
		writeDeviceAuthJSON(w, http.StatusNotFound, map[string]string{"error": "That device code is not valid."})
	case errors.Is(err, deviceauth4ovdb.ErrAuthorizationExpired), errors.Is(err, deviceauth4ovdb.ErrAuthorizationDecided):
		writeDeviceAuthJSON(w, http.StatusConflict, map[string]string{"error": "This device authorization is expired or already decided."})
	case err != nil:
		writeDeviceAuthJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The authorization could not be completed."})
	default:
		writeDeviceAuthJSON(w, http.StatusOK, map[string]string{
			"decision": string(request.Decision), "user_code": request.UserCode,
		})
	}
}

func httpPostDeviceAuthorizationToken(w http.ResponseWriter, r *http.Request) {
	if !requireDeviceAuthProxy(w, r) {
		return
	}
	form, err := readDeviceAuthForm(w, r)
	if err != nil {
		writeOAuthError(w, "invalid_request", err.Error(), http.StatusBadRequest)
		return
	}
	if form.Get("grant_type") != deviceauth4ovdb.DeviceGrantType {
		writeOAuthError(w, "unsupported_grant_type", "unsupported grant_type", http.StatusBadRequest)
		return
	}
	if form.Get("client_id") == "" || form.Get("device_code") == "" {
		writeOAuthError(w, "invalid_request", "client_id and device_code are required", http.StatusBadRequest)
		return
	}
	service, err := newDeviceAuthService(r.Context())
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Device authorization is not configured.", http.StatusServiceUnavailable)
		return
	}
	response, outcome, err := service.Exchange(r.Context(), form.Get("client_id"), form.Get("device_code"))
	if err != nil {
		if errors.Is(err, deviceauth4ovdb.ErrInvalidClient) {
			writeOAuthError(w, "invalid_client", "unknown OAuth client", http.StatusUnauthorized)
			return
		}
		writeOAuthError(w, "temporarily_unavailable", "Token exchange could not be completed.", http.StatusServiceUnavailable)
		return
	}
	switch outcome {
	case deviceauth4ovdb.ExchangeIssued:
		writeDeviceAuthJSON(w, http.StatusOK, response)
	case deviceauth4ovdb.ExchangePending:
		writeOAuthError(w, "authorization_pending", "authorization is still pending", http.StatusBadRequest)
	case deviceauth4ovdb.ExchangeSlowDown:
		writeOAuthError(w, "slow_down", "polling is faster than the permitted interval", http.StatusBadRequest)
	case deviceauth4ovdb.ExchangeDenied:
		writeOAuthError(w, "access_denied", "the user denied this authorization", http.StatusBadRequest)
	case deviceauth4ovdb.ExchangeExpired, deviceauth4ovdb.ExchangeInvalid:
		writeOAuthError(w, "expired_token", "device authorization is not valid", http.StatusBadRequest)
	default:
		writeOAuthError(w, "invalid_grant", "device authorization was already used", http.StatusBadRequest)
	}
}

func httpGetDeviceAuthorizationUserInfo(w http.ResponseWriter, r *http.Request) {
	if !requireDeviceAuthProxy(w, r) {
		return
	}
	token := bearerToken(r)
	if token == "" {
		writeOAuthError(w, "invalid_token", "a bearer token is required", http.StatusUnauthorized)
		return
	}
	service, err := newDeviceAuthService(r.Context())
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Device authorization is not configured.", http.StatusServiceUnavailable)
		return
	}
	response, err := service.Authenticate(r.Context(), token)
	if errors.Is(err, deviceauth4ovdb.ErrInvalidToken) {
		writeOAuthError(w, "invalid_token", "the bearer token is expired or revoked", http.StatusUnauthorized)
		return
	}
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Token authentication could not be completed.", http.StatusServiceUnavailable)
		return
	}
	writeDeviceAuthJSON(w, http.StatusOK, response)
}

func httpPostDeviceAuthorizationRevoke(w http.ResponseWriter, r *http.Request) {
	if !requireDeviceAuthProxy(w, r) {
		return
	}
	form, err := readDeviceAuthForm(w, r)
	if err != nil {
		writeOAuthError(w, "invalid_request", err.Error(), http.StatusBadRequest)
		return
	}
	service, err := newDeviceAuthService(r.Context())
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Device authorization is not configured.", http.StatusServiceUnavailable)
		return
	}
	token := form.Get("token")
	if token == "" {
		token = bearerToken(r)
	}
	if err = service.Revoke(r.Context(), token); err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Token revocation could not be completed.", http.StatusServiceUnavailable)
		return
	}
	setDeviceAuthNoStoreHeaders(w.Header())
	w.WriteHeader(http.StatusOK)
}

func readDeviceAuthForm(w http.ResponseWriter, r *http.Request) (url.Values, error) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		return nil, errors.New("Content-Type must be application/x-www-form-urlencoded")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDeviceAuthRequestBytes)
	if err = r.ParseForm(); err != nil {
		return nil, errors.New("request body is not valid form data")
	}
	return r.PostForm, nil
}

func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, prefix) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(header, prefix))
}

func requireDeviceAuthProxy(w http.ResponseWriter, r *http.Request) bool {
	expected := strings.TrimSpace(os.Getenv(const4ovdb.EnvDeviceAuthProxySecret))
	provided := r.Header.Get(deviceAuthProxySecretHeader)
	if expected == "" {
		writeOAuthError(w, "temporarily_unavailable", "Device authorization is not configured.", http.StatusServiceUnavailable)
		return false
	}
	if len(expected) != len(provided) || subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) != 1 {
		writeOAuthError(w, "unauthorized", "Device authorization proxy authentication failed.", http.StatusUnauthorized)
		return false
	}
	return true
}

func writeOAuthError(w http.ResponseWriter, code, description string, status int) {
	writeDeviceAuthJSON(w, status, map[string]string{
		"error": code, "error_description": description,
	})
}

func writeDeviceAuthJSON(w http.ResponseWriter, status int, response any) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(response); err != nil {
		setDeviceAuthNoStoreHeaders(w.Header())
		http.Error(w, "Device authorization response could not be encoded.", http.StatusInternalServerError)
		return
	}
	setDeviceAuthNoStoreHeaders(w.Header())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

func setDeviceAuthNoStoreHeaders(header http.Header) {
	header.Set("Cache-Control", "no-store")
	header.Set("Pragma", "no-cache")
}
