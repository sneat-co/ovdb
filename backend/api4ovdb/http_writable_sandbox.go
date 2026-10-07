package api4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"

	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/sneatauth"
)

const maxWritableSandboxRequestBytes = sandbox4ovdb.MaxQueryBodyBytes + 16*1024

var newWritableSandbox = func(ctx context.Context) (facade4ovdb.WritableSandbox, error) {
	return facade4ovdb.NewConfiguredWritableSandbox(ctx, writableSandboxConfigFromEnvironment())
}

func httpPostWritableSandbox(w http.ResponseWriter, r *http.Request) {
	ctx, owner, ok := authenticateWritableSandbox(w, r)
	if !ok {
		return
	}
	var req struct {
		RequestID string `json:"requestId"`
	}
	if err := decodeSandboxJSON(w, r, &req); err != nil || !safeDemoID(req.RequestID) {
		writeOAuthError(w, "invalid_request", "requestId is required.", http.StatusBadRequest)
		return
	}
	controller, err := configuredWritableSandbox(ctx)
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Writable demo sandboxes are unavailable.", http.StatusServiceUnavailable)
		return
	}
	info, err := controller.Create(ctx, owner, req.RequestID)
	if err != nil {
		writeSandboxServiceError(w, err)
		return
	}
	writeDeviceAuthJSON(w, http.StatusOK, info)
}

func httpGetWritableSandbox(w http.ResponseWriter, r *http.Request) {
	ctx, owner, ok := authenticateWritableSandbox(w, r)
	if !ok {
		return
	}
	controller, err := configuredWritableSandbox(ctx)
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Writable demo sandboxes are unavailable.", http.StatusServiceUnavailable)
		return
	}
	info, err := controller.Get(ctx, owner)
	if err != nil {
		writeSandboxServiceError(w, err)
		return
	}
	writeDeviceAuthJSON(w, http.StatusOK, info)
}

func httpDeleteWritableSandbox(w http.ResponseWriter, r *http.Request) {
	ctx, owner, ok := authenticateWritableSandbox(w, r)
	if !ok {
		return
	}
	controller, err := configuredWritableSandbox(ctx)
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Writable demo sandboxes are unavailable.", http.StatusServiceUnavailable)
		return
	}
	if err = controller.Delete(ctx, owner); err != nil {
		writeSandboxServiceError(w, err)
		return
	}
	writeDeviceAuthJSON(w, http.StatusOK, struct{}{})
}

func httpPostWritableSandboxQuery(w http.ResponseWriter, r *http.Request) {
	ctx, owner, ok := authenticateWritableSandbox(w, r)
	if !ok {
		return
	}
	var req struct {
		Database string `json:"database"`
		SQL      string `json:"sql"`
		Args     []any  `json:"args"`
	}
	decoder, err := sandboxDecoder(w, r)
	if err != nil {
		writeOAuthError(w, "invalid_request", "A valid SQL request is required.", http.StatusBadRequest)
		return
	}
	decoder.UseNumber()
	if err = decoder.Decode(&req); err != nil || req.Database == "" || strings.TrimSpace(req.SQL) == "" || len(req.Args) > 100 {
		writeOAuthError(w, "invalid_request", "A valid database, SQL statement, and up to 100 arguments are required.", http.StatusBadRequest)
		return
	}
	args := make([]any, len(req.Args))
	for i, arg := range req.Args {
		switch v := arg.(type) {
		case json.Number:
			args[i] = v.String()
		case string, bool, nil:
			args[i] = v
		default:
			writeOAuthError(w, "invalid_request", "SQL arguments must be scalar JSON values.", http.StatusBadRequest)
			return
		}
	}
	controller, err := configuredWritableSandbox(ctx)
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Writable demo sandboxes are unavailable.", http.StatusServiceUnavailable)
		return
	}
	result, err := controller.Execute(ctx, owner, req.Database, req.SQL, args)
	if err != nil {
		writeSandboxServiceError(w, err)
		return
	}
	writeDeviceAuthJSON(w, http.StatusOK, result)
}

func authenticateWritableSandbox(w http.ResponseWriter, r *http.Request) (ctx context.Context, owner string, ok bool) {
	verified, err := verifyRequestAndCreateUserContext(w, r, writableSandboxVerificationOptions(r.Method))
	if err != nil {
		return nil, "", false
	}
	token := sneatauth.AuthTokenFromContext(verified)
	if token == nil {
		writeOAuthError(w, "invalid_token", "A registered user identity is required.", http.StatusUnauthorized)
		return nil, "", false
	}
	if hasAnonymousFirebaseProvider(token.Original) {
		writeOAuthError(w, "access_denied", "Writable demo sandboxes are available to registered users only.", http.StatusForbidden)
		return nil, "", false
	}
	if verified.User() == nil || verified.User().GetUserID() == "" || verified.User().GetUserID() != token.UID {
		writeOAuthError(w, "invalid_token", "A registered user identity is required.", http.StatusUnauthorized)
		return nil, "", false
	}
	return verified, verified.User().GetUserID(), true
}

func writableSandboxVerificationOptions(method string) verify.RequestOptions {
	switch method {
	case http.MethodPost:
		return verify.Request(
			verify.AuthenticationRequired(true),
			verify.MinimumContentLength(verify.MinJSONRequestSize),
			verify.MaximumContentLength(int64(maxWritableSandboxRequestBytes)),
		)
	case http.MethodGet, http.MethodDelete:
		return verify.NoContentAuthRequired
	default:
		return verify.NoContentAuthRequired
	}
}

// hasAnonymousFirebaseProvider reads the verified Firebase auth.Token without
// coupling this module to the Firebase SDK. The host adapter stores that token
// in sneatauth.Token.Original after Firebase verification.
func hasAnonymousFirebaseProvider(original any) bool {
	v := reflect.ValueOf(original)
	for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	if !v.IsValid() || v.Kind() != reflect.Struct {
		return false
	}
	firebase := v.FieldByName("Firebase")
	if !firebase.IsValid() {
		return false
	}
	for firebase.Kind() == reflect.Pointer || firebase.Kind() == reflect.Interface {
		if firebase.IsNil() {
			return false
		}
		firebase = firebase.Elem()
	}
	if firebase.Kind() != reflect.Struct {
		return false
	}
	provider := firebase.FieldByName("SignInProvider")
	return provider.IsValid() && provider.Kind() == reflect.String && provider.String() == "anonymous"
}

func configuredWritableSandbox(ctx context.Context) (facade4ovdb.WritableSandbox, error) {
	return newWritableSandbox(ctx)
}

func sandboxDecoder(w http.ResponseWriter, r *http.Request) (*json.Decoder, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxWritableSandboxRequestBytes)
	return json.NewDecoder(r.Body), nil
}
func decodeSandboxJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	d, err := sandboxDecoder(w, r)
	if err != nil {
		return err
	}
	return d.Decode(dst)
}

func writeSandboxServiceError(w http.ResponseWriter, err error) {
	if errors.Is(err, sandbox4ovdb.ErrUnsupportedSandboxSQL) {
		writeOAuthError(w, "invalid_request", sandbox4ovdb.ErrUnsupportedSandboxSQL.Error(), http.StatusBadRequest)
		return
	}
	if errors.Is(err, facade4ovdb.ErrRegisteredSandboxUserRequired) {
		writeOAuthError(w, "access_denied", "Writable demo sandboxes are available to registered users only.", http.StatusForbidden)
		return
	}
	if errors.Is(err, sandbox4ovdb.ErrSandboxBusy) || errors.Is(err, sandbox4ovdb.ErrSandboxExists) {
		w.Header().Set("Retry-After", "30")
		writeOAuthError(w, "slow_down", "A sandbox operation is already in progress or this user already has a sandbox.", http.StatusConflict)
		return
	}
	if errors.Is(err, sandbox4ovdb.ErrSandboxGone) {
		writeOAuthError(w, "not_found", "No active writable sandbox was found.", http.StatusNotFound)
		return
	}
	if strings.Contains(err.Error(), "query result exceeds") || strings.Contains(err.Error(), "growth threshold") || strings.Contains(err.Error(), "database is not part") {
		writeOAuthError(w, "invalid_request", err.Error(), http.StatusBadRequest)
		return
	}
	writeOAuthError(w, "temporarily_unavailable", "The writable sandbox request could not be completed.", http.StatusServiceUnavailable)
}

func writableSandboxConfigFromEnvironment() facade4ovdb.WritableSandboxConfig {
	return facade4ovdb.WritableSandboxConfig{Enabled: strings.EqualFold(os.Getenv("OVDB_SANDBOX_ENABLED"), "true"), NeonAPIKey: os.Getenv("OVDB_SANDBOX_NEON_API_KEY"), NeonProjectID: os.Getenv("OVDB_SANDBOX_NEON_PROJECT_ID"), NeonSourceBranchID: os.Getenv("OVDB_SANDBOX_NEON_SOURCE_BRANCH_ID"), NeonAdminRole: os.Getenv("OVDB_SANDBOX_NEON_ADMIN_ROLE"), NeonWriterPasswordKey: os.Getenv("OVDB_SANDBOX_NEON_WRITER_PASSWORD_KEY")}
}
