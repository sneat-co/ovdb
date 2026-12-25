package api4ovdb

import (
	"errors"
	"net/http"
	"strings"

	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
)

var newDatabaseCatalogue = facade4ovdb.NewDatabaseCatalogue

func httpGetCloudDatabases(w http.ResponseWriter, r *http.Request) {
	identity, ok := authenticateDatabaseCatalogueRequest(w, r)
	if !ok {
		return
	}
	catalogue, err := newDatabaseCatalogue(r.Context())
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Database registration metadata is temporarily unavailable.", http.StatusServiceUnavailable)
		return
	}
	pageSize, err := parseCataloguePageSize(r.URL.Query().Get("pageSize"))
	if err != nil {
		writeOAuthError(w, "invalid_request", "pageSize must be an integer from 1 to 100.", http.StatusBadRequest)
		return
	}
	response, err := catalogue.List(r.Context(), identity.Subject, facade4ovdb.DatabaseCatalogueListRequest{
		Space: r.URL.Query().Get("space"), PageSize: pageSize, PageToken: r.URL.Query().Get("pageToken"),
	})
	switch {
	case errors.Is(err, facade4ovdb.ErrDatabaseCatalogueInvalidRequest):
		writeOAuthError(w, "invalid_request", "The database list request is invalid.", http.StatusBadRequest)
	case errors.Is(err, facade4ovdb.ErrDatabaseCatalogueNotFound):
		// A filtered unavailable Space is intentionally indistinguishable from a
		// missing one; no registration metadata is disclosed.
		writeOAuthError(w, "not_found", "That Space is unavailable.", http.StatusNotFound)
	case err != nil:
		writeOAuthError(w, "temporarily_unavailable", "Database registration metadata is temporarily unavailable.", http.StatusServiceUnavailable)
	default:
		writeDeviceAuthJSON(w, http.StatusOK, response)
	}
}

func httpGetCloudDatabase(w http.ResponseWriter, r *http.Request) {
	identity, ok := authenticateDatabaseCatalogueRequest(w, r)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	if strings.TrimSpace(id) == "" {
		writeOAuthError(w, "invalid_request", "database id is required.", http.StatusBadRequest)
		return
	}
	catalogue, err := newDatabaseCatalogue(r.Context())
	if err != nil {
		writeOAuthError(w, "temporarily_unavailable", "Database registration metadata is temporarily unavailable.", http.StatusServiceUnavailable)
		return
	}
	response, err := catalogue.Get(r.Context(), identity.Subject, id)
	switch {
	case errors.Is(err, facade4ovdb.ErrDatabaseCatalogueNotFound), errors.Is(err, facade4ovdb.ErrDatabaseCatalogueInvalidRequest):
		writeOAuthError(w, "not_found", "That database registration is unavailable.", http.StatusNotFound)
	case err != nil:
		writeOAuthError(w, "temporarily_unavailable", "Database registration metadata is temporarily unavailable.", http.StatusServiceUnavailable)
	default:
		writeDeviceAuthJSON(w, http.StatusOK, response)
	}
}

func authenticateDatabaseCatalogueRequest(w http.ResponseWriter, r *http.Request) (deviceauth4ovdb.UserInfoResponse, bool) {
	return authenticateDeviceWithScope(w, r, deviceauth4ovdb.ScopeDatabasesRead, "Database metadata access requires databases:read. Run ovdb cloud login again.")
}

func parseCataloguePageSize(raw string) (int, error) {
	if raw == "" {
		return facade4ovdb.DatabaseCatalogueDefaultPageSize, nil
	}
	var value int
	for _, digit := range raw {
		if digit < '0' || digit > '9' {
			return 0, errors.New("not a positive integer")
		}
		value = value*10 + int(digit-'0')
		if value > facade4ovdb.DatabaseCatalogueMaxPageSize {
			return 0, errors.New("too large")
		}
	}
	if value < 1 {
		return 0, errors.New("too small")
	}
	return value, nil
}
