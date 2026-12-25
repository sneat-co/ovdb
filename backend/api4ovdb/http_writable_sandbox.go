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
	if err := sandboxDecoder(w, r).Decode(&req); err != nil || !safeDemoID(req.RequestID) {
		writeOAuthError(w, "invalid_request", "requestId is required.", http.StatusBadRequest)
		return
	}
	controller := configuredWritableSandbox(ctx, w)
	if controller == nil {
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
	controller := configuredWritableSandbox(ctx, w)
	if controller == nil {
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
	controller := configuredWritableSandbox(ctx, w)
	if controller == nil {
		return
	}
	if err := controller.Delete(ctx, owner); err != nil {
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
	decoder := sandboxDecoder(w, r)
	decoder.UseNumber()
	if err := decoder.Decode(&req); err != nil || req.Database == "" || strings.TrimSpace(req.SQL) == "" || len(req.Args) > 100 {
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
	controller := configuredWritableSandbox(ctx, w)
	if controller == nil {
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
	if method != http.MethodPost {
		return verify.NoContentAuthRequired
	}
	return verify.Request(
		verify.AuthenticationRequired(true),
		verify.MinimumContentLength(verify.MinJSONRequestSize),
		verify.MaximumContentLength(int64(maxWritableSandboxRequestBytes)),
	)
}

// hasAnonymousFirebaseProvider reads the verified Firebase auth.Token without
// coupling this module to the Firebase SDK. The host adapter stores that token
// in sneatauth.Token.Original after Firebase verification.
func hasAnonymousFirebaseProvider(original any) bool {
	provider := structField(structField(reflect.ValueOf(original), "Firebase"), "SignInProvider")
	return provider.Kind() == reflect.String && provider.String() == "anonymous"
}

// structField returns a field of a struct or of what a pointer or an interface
// refers to. It is the zero Value if there is no such field.
func structField(v reflect.Value, name string) reflect.Value {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}
	}
	return v.FieldByName(name)
}

// configuredWritableSandbox returns nil after it has written an OAuth error.
func configuredWritableSandbox(ctx context.Context, w http.ResponseWriter) facade4ovdb.WritableSandbox {
	controller, err := newWritableSandbox(ctx)
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Writable demo sandboxes are unavailable.", http.StatusServiceUnavailable)
		return nil
	}
	return controller
}

func sandboxDecoder(w http.ResponseWriter, r *http.Request) *json.Decoder {
	r.Body = http.MaxBytesReader(w, r.Body, maxWritableSandboxRequestBytes)
	return json.NewDecoder(r.Body)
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
