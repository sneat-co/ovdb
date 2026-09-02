package facade4ovdb

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	cloud "github.com/openvaultdb/openvaultdb-go/cloud"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-core-modules/userus/dal4userus"
	"github.com/sneat-co/sneat-core-modules/userus/dbo4userus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
)

const (
	// DatabaseCatalogueDefaultPageSize is the public API default.
	DatabaseCatalogueDefaultPageSize = 100
	// DatabaseCatalogueMaxPageSize bounds the response page size. The result is
	// never silently truncated: callers continue with NextPageToken.
	DatabaseCatalogueMaxPageSize       = 100
	maxCatalogueCandidateSpacesPerPage = 64
)

var (
	ErrDatabaseCatalogueInvalidRequest = errors.New("invalid database catalogue request")
	ErrDatabaseCatalogueNotFound       = errors.New("database catalogue entry not found")
	ErrDatabaseCatalogueUnavailable    = errors.New("database catalogue temporarily unavailable")
)

// DatabaseCatalogueListRequest is deliberately expressed in public API terms.
// Space is empty, "personal", or an opaque current Space ID.
type DatabaseCatalogueListRequest struct {
	Space     string
	PageSize  int
	PageToken string
}

// DatabaseCatalogue is a read-only projection over persisted registrations.
// It never calls an OVDB server, GitHub, or token minter.
type DatabaseCatalogue interface {
	List(context.Context, string, DatabaseCatalogueListRequest) (cloud.ListDatabasesResponse, error)
	Get(context.Context, string, string) (cloud.GetDatabaseResponse, error)
}

type databaseCatalogue struct{ db dal.DB }

// NewDatabaseCatalogue creates the backend-owned control-plane catalogue.
func NewDatabaseCatalogue(ctx context.Context) (DatabaseCatalogue, error) {
	db, err := facade.GetSneatDB(ctx)
	if err != nil {
		return nil, fmt.Errorf("get database catalogue control plane: %w", err)
	}
	return &databaseCatalogue{db: db}, nil
}

func (c *databaseCatalogue) List(ctx context.Context, userID string, request DatabaseCatalogueListRequest) (cloud.ListDatabasesResponse, error) {
	if strings.TrimSpace(userID) == "" || request.PageSize < 0 || request.PageSize > DatabaseCatalogueMaxPageSize {
		return cloud.ListDatabasesResponse{}, ErrDatabaseCatalogueInvalidRequest
	}
	entries, nextPageToken, err := c.listPage(ctx, userID, request)
	if err != nil {
		return cloud.ListDatabasesResponse{}, err
	}
	response := cloud.ListDatabasesResponse{Databases: entries, NextPageToken: nextPageToken}
	if response.Databases == nil {
		response.Databases = []cloud.Database{}
	}
	return response, nil
}

func (c *databaseCatalogue) Get(ctx context.Context, userID, id string) (cloud.GetDatabaseResponse, error) {
	spaceID, ok := catalogueIDSpace(id)
	if strings.TrimSpace(userID) == "" || !ok {
		return cloud.GetDatabaseResponse{}, ErrDatabaseCatalogueNotFound
	}
	entries, available, err := c.registrationsForSpace(ctx, userID, spaceID, false)
	if err != nil {
		return cloud.GetDatabaseResponse{}, err
	}
	if !available {
		return cloud.GetDatabaseResponse{}, ErrDatabaseCatalogueNotFound
	}
	for _, entry := range entries {
		if entry.ID == id {
			return cloud.GetDatabaseResponse{Database: entry}, nil
		}
	}
	return cloud.GetDatabaseResponse{}, ErrDatabaseCatalogueNotFound
}

func (c *databaseCatalogue) listPage(ctx context.Context, userID string, request DatabaseCatalogueListRequest) ([]cloud.Database, string, error) {
	pageSize := request.PageSize
	if pageSize == 0 {
		pageSize = DatabaseCatalogueDefaultPageSize
	}
	spaceIDs, filter, personalOnly, err := c.catalogueSpaceCandidates(ctx, userID, request.Space)
	if err != nil {
		return nil, "", err
	}
	cursor, err := parseCatalogueCursor(request.PageToken, filter)
	if err != nil {
		return nil, "", err
	}
	start := 0
	if cursor.SpaceID != "" {
		found := false
		for i, spaceID := range spaceIDs {
			currentSpaceID := string(spaceID)
			if currentSpaceID > cursor.SpaceID {
				start, found = i, true
				break
			}
			if currentSpaceID != cursor.SpaceID {
				continue
			}
			start, found = i, true
			if cursor.DatabaseID == "" {
				start++
			}
			break
		}
		if !found {
			// Candidate Spaces are a current, non-authoritative user summary. A
			// deleted Space must behave as a strict keyset boundary, not invalidate
			// the continuation token or replay earlier registrations.
			start = len(spaceIDs)
		}
	}
	result := make([]cloud.Database, 0, pageSize)
	processed := 0
	for i := start; i < len(spaceIDs) && processed < maxCatalogueCandidateSpacesPerPage; i++ {
		spaceID := spaceIDs[i]
		entries, available, entryErr := c.registrationsForSpace(ctx, userID, spaceID, personalOnly)
		processed++
		if entryErr != nil {
			return nil, "", entryErr
		}
		if !available {
			if filter != "" {
				return nil, "", ErrDatabaseCatalogueNotFound
			}
			continue
		}
		sort.Slice(entries, func(left, right int) bool { return entries[left].ID < entries[right].ID })
		entryStart := 0
		if cursor.SpaceID == string(spaceID) && cursor.DatabaseID != "" {
			for entryStart < len(entries) && entries[entryStart].ID <= cursor.DatabaseID {
				entryStart++
			}
		}
		for entryIndex := entryStart; entryIndex < len(entries); entryIndex++ {
			entry := entries[entryIndex]
			result = append(result, entry)
			if len(result) == pageSize {
				// Avoid emitting a misleading extra empty page when this is the
				// final target in the final candidate Space.
				if i == len(spaceIDs)-1 && entryIndex == len(entries)-1 {
					return result, "", nil
				}
				return result, cataloguePageToken(filter, string(spaceID), entry.ID), nil
			}
		}
		cursor = catalogueCursor{} // A cursor applies only to its original Space.
	}
	if start+processed < len(spaceIDs) {
		lastProcessed := spaceIDs[start+processed-1]
		return result, cataloguePageToken(filter, string(lastProcessed), ""), nil
	}
	return result, "", nil
}

func (c *databaseCatalogue) catalogueSpaceCandidates(ctx context.Context, userID, requestedSpace string) ([]coretypes.SpaceID, string, bool, error) {
	requestedSpace = strings.TrimSpace(requestedSpace)
	if requestedSpace != "" && requestedSpace != "personal" {
		if err := dbo4spaceus.ValidateSpaceID(coretypes.SpaceID(requestedSpace)); err != nil {
			return nil, "", false, ErrDatabaseCatalogueInvalidRequest
		}
		// An explicit Space selector needs no User profile: the current root
		// Space is the membership authority and is loaded on the bounded read.
		return []coretypes.SpaceID{coretypes.SpaceID(requestedSpace)}, requestedSpace, false, nil
	}
	var spaceIDs []coretypes.SpaceID
	var filter string
	var personalOnly bool
	err := c.db.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		user, err := dal4userus.GetUserByID(ctx, tx, userID)
		if record.IsNotFound(err) || (err == nil && !user.Record.Exists()) {
			// Device approval creates an authenticated subject, not necessarily a
			// core User profile. An absent profile has no candidate Spaces; it is
			// not a datastore outage and must not cause a registration write.
			if requestedSpace != "" {
				return ErrDatabaseCatalogueNotFound
			}
			spaceIDs, filter, personalOnly = nil, "", false
			return nil
		}
		if err != nil {
			return ErrDatabaseCatalogueUnavailable
		}
		spaceIDs, filter, personalOnly, err = catalogueCandidateSpaces(user.Data, requestedSpace)
		return err
	})
	if err != nil {
		return nil, "", false, err
	}
	sort.Slice(spaceIDs, func(i, j int) bool { return spaceIDs[i] < spaceIDs[j] })
	return spaceIDs, filter, personalOnly, nil
}

func (c *databaseCatalogue) registrationsForSpace(ctx context.Context, userID string, spaceID coretypes.SpaceID, personalOnly bool) ([]cloud.Database, bool, error) {
	var entries []cloud.Database
	var available bool
	err := c.db.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		// Firestore may retry a read-only transaction. Do not retain an earlier
		// attempt's accessible records if a later attempt sees revoked access.
		entries, available = nil, false
		space := dbo4spaceus.NewSpaceEntry(spaceID)
		if err := tx.Get(ctx, space.Record); err != nil {
			if record.IsNotFound(err) {
				return nil
			}
			return ErrDatabaseCatalogueUnavailable
		}
		if !isCurrentCatalogueSpace(space.Data, userID, personalOnly) {
			return nil
		}
		loaded, err := registrationsForCurrentSpace(ctx, tx, spaceID, space.Data)
		if err != nil {
			return err
		}
		entries, available = loaded, true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return entries, available, nil
}

func catalogueCandidateSpaces(user *dbo4userus.UserDbo, requested string) ([]coretypes.SpaceID, string, bool, error) {
	if requested == "personal" {
		spaceID := user.GetPersonalSpaceID()
		if spaceID == "" {
			return nil, "", false, ErrDatabaseCatalogueNotFound
		}
		return []coretypes.SpaceID{spaceID}, "personal", true, nil
	}
	if requested != "" {
		if err := dbo4spaceus.ValidateSpaceID(coretypes.SpaceID(requested)); err != nil {
			return nil, "", false, ErrDatabaseCatalogueInvalidRequest
		}
		return []coretypes.SpaceID{coretypes.SpaceID(requested)}, requested, false, nil
	}
	// The user summary is an enumeration aid only. Every returned ID is checked
	// against the current root Space record before any registration is exposed.
	ids := append([]string(nil), user.SpaceIDs...)
	for id := range user.Spaces {
		ids = append(ids, id)
	}
	spaces := make([]coretypes.SpaceID, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if dbo4spaceus.ValidateSpaceID(coretypes.SpaceID(id)) != nil {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		spaces = append(spaces, coretypes.SpaceID(id))
	}
	return spaces, "", false, nil
}

func isCurrentCatalogueSpace(space *dbo4spaceus.SpaceDbo, userID string, personalOnly bool) bool {
	return space != nil && space.Status == dbmodels.StatusActive && space.HasUserID(userID) &&
		(!personalOnly || coretypes.CanonicalSpaceType(space.Type) == coretypes.SpaceTypePersonal)
}

func registrationsForCurrentSpace(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, space *dbo4spaceus.SpaceDbo) ([]cloud.Database, error) {
	spaceType := string(coretypes.CanonicalSpaceType(space.Type))
	spaceName := strings.TrimSpace(space.Title)
	entries := make([]cloud.Database, 0, 3)

	server := dal4ovdb.NewServerGrantEntry(spaceID)
	if err := tx.Get(ctx, server.Record); err == nil && isSafeServerRegistration(server.Data) {
		entries = append(entries, cloud.Database{
			ID: stableCatalogueID("server", string(spaceID), server.Data.HostURL, server.Data.DatabaseID), Name: server.Data.DatabaseID,
			SpaceID: string(spaceID), SpaceType: spaceType, SpaceName: spaceName, Provider: "server", Status: server.Data.Status,
			ServerURL: server.Data.HostURL, ServerDatabaseID: server.Data.DatabaseID,
			CreatedAt: catalogueTime(server.Data.CreatedAt), UpdatedAt: catalogueTime(server.Data.UpdatedAt),
		})
	} else if !record.IsNotFound(err) {
		return nil, ErrDatabaseCatalogueUnavailable
	}

	connection, connectionErr := dal4ovdb.GetConnectionForSpace(ctx, tx, SneatAppApplicationID, string(spaceID))
	if connectionErr != nil && !errors.Is(connectionErr, connection4ovdb.ErrConnectionNotFound) {
		return nil, ErrDatabaseCatalogueUnavailable
	}
	if connectionErr == nil && isSafeGitHubConnection(connection) {
		entries = append(entries, githubConnectionCatalogueEntry(spaceID, spaceType, spaceName, connection))
	}

	grant := dal4ovdb.NewGitHubGrantEntry(spaceID)
	if err := tx.Get(ctx, grant.Record); err == nil && isSafeGitHubGrant(grant.Data) {
		legacy := githubGrantCatalogueEntry(spaceID, spaceType, spaceName, grant.Data)
		if !hasGitHubTarget(entries, legacy) {
			entries = append(entries, legacy)
		}
	} else if !record.IsNotFound(err) {
		return nil, ErrDatabaseCatalogueUnavailable
	}
	return entries, nil
}

func githubConnectionCatalogueEntry(spaceID coretypes.SpaceID, spaceType, spaceName string, connection *connection4ovdb.Connection) cloud.Database {
	repository := canonicalGitHubRepository(connection.Owner + "/" + connection.Name)
	return cloud.Database{
		ID: stableCatalogueID("github", string(spaceID), repository, connection.Branch, catalogueManagedPath(spaceID)), Name: repository,
		SpaceID: string(spaceID), SpaceType: spaceType, SpaceName: spaceName, Provider: "github", Status: githubConnectionStatus(connection.Onboarding.State),
		Repository: repository, Branch: connection.Branch, Path: "sneat/spaces/" + string(spaceID) + "/",
		CreatedAt: catalogueTime(connection.CreatedAt), UpdatedAt: catalogueTime(connection.UpdatedAt),
	}
}

func githubGrantCatalogueEntry(spaceID coretypes.SpaceID, spaceType, spaceName string, grant *dbo4ovdb.GitHubGrantDbo) cloud.Database {
	repository := canonicalGitHubRepository(grant.Repo)
	path := legacyGrantManagedPath(spaceID)
	return cloud.Database{
		ID: stableCatalogueID("github", string(spaceID), repository, grant.Branch, path), Name: repository,
		SpaceID: string(spaceID), SpaceType: spaceType, SpaceName: spaceName, Provider: "github", Status: grant.Status,
		Repository: repository, Branch: grant.Branch, Path: path,
		CreatedAt: catalogueTime(grant.CreatedAt), UpdatedAt: catalogueTime(grant.UpdatedAt),
	}
}

func catalogueManagedPath(spaceID coretypes.SpaceID) string {
	return "sneat/spaces/" + string(spaceID) + "/"
}

// legacyGrantManagedPath is the persisted migration target used by the
// pre-connection GitHub writer. It is intentionally distinct from the current
// `sneat/spaces/{id}/` export target, even when repository and branch match.
func legacyGrantManagedPath(spaceID coretypes.SpaceID) string {
	return "spaces/" + string(spaceID) + "/"
}

func canonicalGitHubRepository(value string) string { return strings.ToLower(strings.TrimSpace(value)) }

func isSafeServerRegistration(grant *dbo4ovdb.ServerGrantDbo) bool {
	if grant == nil || dbo4ovdb.ValidateOvdbHostURL(grant.HostURL) != nil || dbo4ovdb.ValidateOvdbDatabaseID(grant.DatabaseID) != nil || !isSafeGrantStatus(grant.Status) {
		return false
	}
	parsed, err := url.Parse(grant.HostURL)
	return err == nil && parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
}

func isSafeGitHubGrant(grant *dbo4ovdb.GitHubGrantDbo) bool {
	return grant != nil && dbo4ovdb.ValidateRepo(grant.Repo) == nil && strings.TrimSpace(grant.Branch) != "" && isSafeGrantStatus(grant.Status)
}

func isSafeGitHubConnection(connection *connection4ovdb.Connection) bool {
	return connection != nil && strings.TrimSpace(connection.ID) != "" && dbo4ovdb.ValidateRepo(connection.Owner+"/"+connection.Name) == nil && strings.TrimSpace(connection.Branch) != ""
}

func isSafeGrantStatus(status string) bool {
	switch status {
	case dbo4ovdb.GrantStatusActive, dbo4ovdb.GrantStatusRevoked, dbo4ovdb.GrantStatusBroken:
		return true
	default:
		return false
	}
}

func hasGitHubTarget(entries []cloud.Database, candidate cloud.Database) bool {
	for _, entry := range entries {
		if entry.Provider == "github" && entry.SpaceID == candidate.SpaceID && canonicalGitHubRepository(entry.Repository) == canonicalGitHubRepository(candidate.Repository) && entry.Branch == candidate.Branch && entry.Path == candidate.Path {
			return true
		}
	}
	return false
}

func githubConnectionStatus(state connection4ovdb.OnboardingState) string {
	switch state {
	case connection4ovdb.OnboardingReady:
		return dbo4ovdb.GrantStatusActive
	case connection4ovdb.OnboardingDisconnected:
		return dbo4ovdb.GrantStatusRevoked
	case connection4ovdb.OnboardingChecksFailed, connection4ovdb.OnboardingClosedUnmerged, connection4ovdb.OnboardingFailed:
		return dbo4ovdb.GrantStatusBroken
	default:
		return "onboarding"
	}
}

func stableCatalogueID(parts ...string) string {
	if len(parts) < 2 {
		panic("catalogue id requires a kind and Space id")
	}
	space := base64.RawURLEncoding.EncodeToString([]byte(parts[1]))
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return fmt.Sprintf("db1%03d%s%s", len(space), space, base64.RawURLEncoding.EncodeToString(digest[:]))
}

func catalogueTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	copy := value.UTC()
	return &copy
}

type catalogueCursor struct {
	SpaceID    string
	DatabaseID string
}

func cataloguePageToken(filter, spaceID, databaseID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte("2\n" + filter + "\n" + spaceID + "\n" + databaseID))
}

func parseCatalogueCursor(token, filter string) (catalogueCursor, error) {
	if token == "" {
		return catalogueCursor{}, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return catalogueCursor{}, ErrDatabaseCatalogueInvalidRequest
	}
	parts := strings.Split(string(decoded), "\n")
	if len(parts) != 4 || parts[0] != "2" || parts[1] != filter || dbo4spaceus.ValidateSpaceID(coretypes.SpaceID(parts[2])) != nil || (parts[3] != "" && !isSafeOpaqueDatabaseID(parts[3])) {
		return catalogueCursor{}, ErrDatabaseCatalogueInvalidRequest
	}
	return catalogueCursor{SpaceID: parts[2], DatabaseID: parts[3]}, nil
}

func catalogueIDSpace(value string) (coretypes.SpaceID, bool) {
	if !strings.HasPrefix(value, "db1") || len(value) < 6 {
		return "", false
	}
	length := 0
	for _, char := range value[3:6] {
		if char < '0' || char > '9' {
			return "", false
		}
		length = length*10 + int(char-'0')
	}
	if length == 0 || len(value) != 6+length+base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return "", false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value[6 : 6+length])
	if err != nil || dbo4spaceus.ValidateSpaceID(coretypes.SpaceID(decoded)) != nil {
		return "", false
	}
	if _, err = base64.RawURLEncoding.DecodeString(value[6+length:]); err != nil {
		return "", false
	}
	return coretypes.SpaceID(decoded), true
}

func isSafeOpaqueDatabaseID(value string) bool {
	_, ok := catalogueIDSpace(value)
	return ok
}
