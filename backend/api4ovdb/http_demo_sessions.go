package api4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/sneat-co/ovdb/backend/demo4ovdb"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
)

const maxDemoSessionRequestBytes = 16 * 1024

var newDemoSessions = facade4ovdb.NewDemoSessions

func httpPostDemoSession(w http.ResponseWriter, r *http.Request) {
	identity, ok := authenticateDemoSessionRequest(w, r)
	if !ok {
		return
	}
	var request facade4ovdb.DemoSessionRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxDemoSessionRequestBytes)
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !validDemoRequest(request) {
		writeOAuthError(w, "invalid_request", "A valid Listus demo session request is required.", http.StatusBadRequest)
		return
	}
	controller, err := newDemoSessions(r.Context())
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Demo sessions are disabled.", http.StatusServiceUnavailable)
		return
	}
	trustedCtx := facade4ovdb.WithDemoRemoteClientInfo(r.Context(), apicore.GetRemoteClientInfo(r))
	response, err := controller.Create(trustedCtx, identity.Subject, request)
	if err != nil {
		if errors.Is(err, demo4ovdb.ErrBusy) || errors.Is(err, demo4ovdb.ErrRateLimited) {
			w.Header().Set("Retry-After", "60")
			writeOAuthError(w, "slow_down", "Another demo session operation is still settling. Retry shortly.", http.StatusTooManyRequests)
			return
		}
		if errors.Is(err, demo4ovdb.ErrCapacity) || errors.Is(err, demo4ovdb.ErrDisabled) {
			writeOAuthError(w, "temporarily_unavailable", "Demo session creation is unavailable.", http.StatusServiceUnavailable)
			return
		}
		writeOAuthError(w, "temporarily_unavailable", "Demo session could not be provisioned.", http.StatusServiceUnavailable)
		return
	}
	writeDeviceAuthJSON(w, http.StatusOK, response)
}

func httpGetDemoSession(w http.ResponseWriter, r *http.Request) {
	identity, ok := authenticateDemoSessionRequest(w, r)
	if !ok {
		return
	}
	getDemoSessionForOwner(w, r, r.Context(), identity.Subject)
}

// httpGetDemoSessionBrowser is deliberately separate from the public SDK
// device-token endpoint. The Cloudflare browser relay calls this backend path
// only after Firebase verification; it never reuses a device credential.
func httpGetDemoSessionBrowser(w http.ResponseWriter, r *http.Request) {
	ctx, err := verifyRequestAndCreateUserContext(w, r, verify.NoContentAuthRequired)
	if err != nil {
		return
	}
	getDemoSessionForOwner(w, r, ctx, ctx.User().GetUserID())
}

func getDemoSessionForOwner(w http.ResponseWriter, r *http.Request, ctx context.Context, ownerID string) {
	spaceID := r.URL.Query().Get("spaceId")
	if !safeDemoID(spaceID) {
		writeOAuthError(w, "invalid_request", "spaceId is required.", http.StatusBadRequest)
		return
	}
	controller, err := newDemoSessions(ctx)
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Demo sessions are disabled.", http.StatusServiceUnavailable)
		return
	}
	response, err := controller.Get(ctx, ownerID, spaceID)
	if err != nil {
		writeOAuthError(w, "not_found", "That demo session is unavailable.", http.StatusNotFound)
		return
	}
	writeDeviceAuthJSON(w, http.StatusOK, response)
}

func httpPostEndDemoSession(w http.ResponseWriter, r *http.Request) {
	identity, ok := authenticateDemoSessionRequest(w, r)
	if !ok {
		return
	}
	var request struct {
		SessionID string `json:"sessionId"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDemoSessionRequestBytes)
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !safeDemoID(request.SessionID) {
		writeOAuthError(w, "invalid_request", "sessionId is required.", http.StatusBadRequest)
		return
	}
	controller, err := newDemoSessions(r.Context())
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Demo sessions are disabled.", http.StatusServiceUnavailable)
		return
	}
	if err = controller.End(r.Context(), identity.Subject, request.SessionID); err != nil {
		writeOAuthError(w, "not_found", "That demo session is unavailable.", http.StatusNotFound)
		return
	}
	writeDeviceAuthJSON(w, http.StatusOK, struct{}{})
}

func authenticateDemoSessionRequest(w http.ResponseWriter, r *http.Request) (deviceauth4ovdb.UserInfoResponse, bool) {
	if !requireDeviceAuthProxy(w, r) {
		return deviceauth4ovdb.UserInfoResponse{}, false
	}
	token := bearerToken(r)
	if token == "" {
		writeOAuthError(w, "invalid_token", "a bearer token is required", http.StatusUnauthorized)
		return deviceauth4ovdb.UserInfoResponse{}, false
	}
	service, err := newDeviceAuthService(r.Context())
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Device authorization is not configured.", http.StatusServiceUnavailable)
		return deviceauth4ovdb.UserInfoResponse{}, false
	}
	identity, err := service.Authenticate(r.Context(), token)
	if errors.Is(err, deviceauth4ovdb.ErrInvalidToken) {
		writeOAuthError(w, "invalid_token", "the bearer token is expired or revoked", http.StatusUnauthorized)
		return deviceauth4ovdb.UserInfoResponse{}, false
	}
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Token authentication could not be completed.", http.StatusServiceUnavailable)
		return deviceauth4ovdb.UserInfoResponse{}, false
	}
	if !hasDeviceAuthScope(identity.Scope, deviceauth4ovdb.ScopeDemoWrite) {
		writeOAuthError(w, "insufficient_scope", "Demo sessions require demo:write. Run ovdb cloud login again.", http.StatusForbidden)
		return deviceauth4ovdb.UserInfoResponse{}, false
	}
	return identity, true
}

func validDemoRequest(request facade4ovdb.DemoSessionRequest) bool {
	return safeDemoID(request.RequestID) && request.App == "listus" && request.LocalPort > 0 && request.LocalPort <= 65535 && strings.TrimSpace(request.OriginToken) != ""
}
func safeDemoID(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}
