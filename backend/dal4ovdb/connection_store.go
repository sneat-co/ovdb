package dal4ovdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
)

const (
	connectionsCollection      = "ovdbConnections"
	sessionsCollection         = "ovdbConnectionSessions"
	spaceConnectionsCollection = "ovdbSpaceConnections"
)

type spaceConnectionRef struct {
	ApplicationID string `json:"applicationId" firestore:"applicationId"`
	SpaceID       string `json:"spaceId" firestore:"spaceId"`
	ConnectionID  string `json:"connectionId" firestore:"connectionId"`
}

// ConnectionStore persists only OpenVaultDB control metadata in the host's
// DALgo database. GitHub tokens and Space snapshots are not accepted by its
// model types.
type ConnectionStore struct{ db dal.DB }

func NewConnectionStore(db dal.DB) (*ConnectionStore, error) {
	if db == nil {
		return nil, fmt.Errorf("DALgo database is required")
	}
	return &ConnectionStore{db: db}, nil
}

func (s *ConnectionStore) GetConnection(ctx context.Context, id string) (*connection4ovdb.Connection, error) {
	connection := new(connection4ovdb.Connection)
	r := record.NewRecordWithData(record.NewKeyWithID(connectionsCollection, id), connection)
	if err := s.db.Get(ctx, r); err != nil {
		if record.IsNotFound(err) {
			return nil, connection4ovdb.ErrConnectionNotFound
		}
		return nil, err
	}
	return cloneConnection(connection), nil
}

func (s *ConnectionStore) GetConnectionForSpace(ctx context.Context, applicationID, spaceID string) (*connection4ovdb.Connection, error) {
	return GetConnectionForSpace(ctx, s.db, applicationID, spaceID)
}

// GetConnectionForSpace reads the GitHub repository storage binding for a
// Space through the supplied session. Keeping this helper session-scoped lets
// the catalogue read current Space authority and persisted registrations in one
// read-only transaction.
func GetConnectionForSpace(ctx context.Context, getter dal.ReadSession, applicationID, spaceID string) (*connection4ovdb.Connection, error) {
	if strings.TrimSpace(applicationID) == "" || strings.TrimSpace(spaceID) == "" {
		return nil, fmt.Errorf("application and Space ids are required")
	}
	ref := new(spaceConnectionRef)
	key := record.NewKeyWithID(spaceConnectionsCollection, spaceConnectionRefID(applicationID, spaceID))
	r := record.NewRecordWithData(key, ref)
	if err := getter.Get(ctx, r); err != nil {
		if record.IsNotFound(err) {
			return nil, connection4ovdb.ErrConnectionNotFound
		}
		return nil, err
	}
	if ref.ApplicationID != applicationID || ref.SpaceID != spaceID || strings.TrimSpace(ref.ConnectionID) == "" {
		return nil, fmt.Errorf("invalid connection reference for Space: corrupt identity")
	}
	connection := new(connection4ovdb.Connection)
	connectionRecord := record.NewRecordWithData(record.NewKeyWithID(connectionsCollection, ref.ConnectionID), connection)
	if err := getter.Get(ctx, connectionRecord); err != nil {
		if record.IsNotFound(err) {
			return nil, connection4ovdb.ErrConnectionNotFound
		}
		return nil, err
	}
	if connection.ID != ref.ConnectionID || connection.ApplicationID != applicationID || !containsString(connection.SpaceIDs, spaceID) {
		return nil, fmt.Errorf("invalid connection reference for Space: corrupt connection identity")
	}
	return cloneConnection(connection), nil
}

func (s *ConnectionStore) EnsureConnection(ctx context.Context, candidate *connection4ovdb.Connection) (connection *connection4ovdb.Connection, created bool, err error) {
	if candidate == nil {
		return nil, false, fmt.Errorf("connection is required")
	}
	if err = candidate.Validate(); err != nil {
		return nil, false, err
	}
	err = s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		created = false
		existing, getErr := getConnectionTx(ctx, tx, candidate.ID)
		if errors.Is(getErr, connection4ovdb.ErrConnectionNotFound) {
			created = true
			connection = cloneConnection(candidate)
		} else if getErr != nil {
			return getErr
		} else {
			if existing.ApplicationID != candidate.ApplicationID || existing.RepositoryID != candidate.RepositoryID || existing.Branch != candidate.Branch {
				return fmt.Errorf("stable repository connection identity conflicts with existing metadata")
			}
			connection = existing
			for _, spaceID := range candidate.SpaceIDs {
				if !containsString(connection.SpaceIDs, spaceID) {
					connection.SpaceIDs = append(connection.SpaceIDs, spaceID)
				}
			}
			connection.InstallationID = candidate.InstallationID
			connection.Owner = candidate.Owner
			connection.Name = candidate.Name
			connection.UpdatedAt = candidate.UpdatedAt
		}
		return putConnectionTx(ctx, tx, connection)
	})
	if err != nil {
		return nil, false, err
	}
	return cloneConnection(connection), created, nil
}

func (s *ConnectionStore) UpdateConnection(ctx context.Context, id string, update func(connection *connection4ovdb.Connection) error) (connection *connection4ovdb.Connection, err error) {
	if strings.TrimSpace(id) == "" || update == nil {
		return nil, fmt.Errorf("connection id and update function are required")
	}
	err = s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		current, getErr := getConnectionTx(ctx, tx, id)
		if getErr != nil {
			return getErr
		}
		if updateErr := update(current); updateErr != nil {
			return updateErr
		}
		if putErr := putConnectionTx(ctx, tx, current); putErr != nil {
			return putErr
		}
		connection = cloneConnection(current)
		return nil
	})
	return connection, err
}

func getConnectionTx(ctx context.Context, tx dal.ReadwriteTransaction, id string) (*connection4ovdb.Connection, error) {
	connection := new(connection4ovdb.Connection)
	key := record.NewKeyWithID(connectionsCollection, id)
	r := record.NewRecordWithData(key, connection)
	if err := tx.Get(ctx, r); err != nil {
		if record.IsNotFound(err) {
			return nil, connection4ovdb.ErrConnectionNotFound
		}
		return nil, err
	}
	return cloneConnection(connection), nil
}

func putConnectionTx(ctx context.Context, tx dal.ReadwriteTransaction, connection *connection4ovdb.Connection) error {
	if err := connection.Validate(); err != nil {
		return err
	}
	type pendingRef struct {
		key *record.Key
		ref *spaceConnectionRef
	}
	refs := make([]pendingRef, 0, len(connection.SpaceIDs))
	for _, spaceID := range connection.SpaceIDs {
		refKey := record.NewKeyWithID(spaceConnectionsCollection, spaceConnectionRefID(connection.ApplicationID, spaceID))
		existing := new(spaceConnectionRef)
		existingRecord := record.NewRecordWithData(refKey, existing)
		if err := tx.Get(ctx, existingRecord); err == nil {
			if existing.ApplicationID != connection.ApplicationID || existing.SpaceID != spaceID || existing.ConnectionID != connection.ID {
				return fmt.Errorf("repository connection conflict for Space %q", spaceID)
			}
		} else if !record.IsNotFound(err) {
			return err
		}
		ref := &spaceConnectionRef{ApplicationID: connection.ApplicationID, SpaceID: spaceID, ConnectionID: connection.ID}
		refs = append(refs, pendingRef{key: refKey, ref: ref})
	}
	connectionKey := record.NewKeyWithID(connectionsCollection, connection.ID)
	connectionRecord := record.NewRecordWithData(connectionKey, connection)
	if err := tx.Set(ctx, connectionRecord); err != nil {
		return err
	}
	for _, pending := range refs {
		refRecord := record.NewRecordWithData(pending.key, pending.ref)
		if err := tx.Set(ctx, refRecord); err != nil {
			return err
		}
	}
	return nil
}

func cloneConnection(connection *connection4ovdb.Connection) *connection4ovdb.Connection {
	if connection == nil {
		return nil
	}
	clone := *connection
	clone.SpaceIDs = append([]string(nil), connection.SpaceIDs...)
	return &clone
}

func spaceConnectionRefID(applicationID, spaceID string) string {
	identity := applicationID + "\x00" + spaceID
	identityBytes := []byte(identity)
	digest := sha256.Sum256(identityBytes)
	return hex.EncodeToString(digest[:])
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (s *ConnectionStore) CreateSession(ctx context.Context, session *connection4ovdb.Session) error {
	if session == nil {
		return fmt.Errorf("session is required")
	}
	if err := session.Validate(); err != nil {
		return err
	}
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		key := record.NewKeyWithID(sessionsCollection, session.ID)
		existing := new(connection4ovdb.Session)
		r := record.NewRecordWithData(key, existing)
		if err := tx.Get(ctx, r); err == nil {
			return fmt.Errorf("connection session %q already exists", session.ID)
		} else if !record.IsNotFound(err) {
			return err
		}
		return tx.Set(ctx, record.NewRecordWithData(key, session))
	})
}

func (s *ConnectionStore) ConsumeSession(ctx context.Context, id string, nonceHash []byte, applicationID, userID string, now time.Time) (consumed *connection4ovdb.Session, err error) {
	err = s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		key := record.NewKeyWithID(sessionsCollection, id)
		session := new(connection4ovdb.Session)
		r := record.NewRecordWithData(key, session)
		if getErr := tx.Get(ctx, r); getErr != nil {
			if record.IsNotFound(getErr) {
				return connection4ovdb.ErrSessionNotFound
			}
			return getErr
		}
		if session.ConsumedAt != nil {
			return connection4ovdb.ErrSessionConsumed
		}
		if !now.Before(session.ExpiresAt) {
			return connection4ovdb.ErrSessionExpired
		}
		if !connection4ovdb.NonceHashMatches(session.NonceHash, nonceHash) {
			return connection4ovdb.ErrSessionNonce
		}
		if session.ApplicationID != applicationID || session.UserID != userID {
			return connection4ovdb.ErrSessionIdentity
		}
		session.ConsumedAt = &now
		if setErr := tx.Set(ctx, r); setErr != nil {
			return setErr
		}
		copy := *session
		copy.NonceHash = append([]byte(nil), session.NonceHash...)
		consumed = &copy
		return nil
	})
	return consumed, err
}

var _ connection4ovdb.Store = (*ConnectionStore)(nil)
var _ connection4ovdb.SessionStore = (*ConnectionStore)(nil)
