package dal4ovdb

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/demo4ovdb"
)

const (
	demoSessionsCollection = "demoSessions"
	demoOwnersCollection   = "demoSessionOwners"
	demoCapacityCollection = "demoSessionCapacity"
	demoCapacityID         = "active"
)

// demoSessionRecord excludes all raw credentials: origin token, connector
// token, Cloudflare API token, and local origin URL. IDs and the public proxy
// first-party proxy URL are the only durable transport metadata.
type demoSessionRecord struct {
	ID                 string    `json:"id" firestore:"id"`
	OwnerUserID        string    `json:"ownerUserId" firestore:"ownerUserId"`
	SpaceID            string    `json:"spaceId" firestore:"spaceId"`
	RequestID          string    `json:"requestId" firestore:"requestId"`
	OriginTokenHash    string    `json:"originTokenHash" firestore:"originTokenHash"`
	ProxyURL           string    `json:"proxyUrl" firestore:"proxyUrl"`
	ExpiresAt          time.Time `json:"expiresAt" firestore:"expiresAt"`
	LocalPort          int       `json:"localPort" firestore:"localPort"`
	State              string    `json:"state" firestore:"state"`
	TunnelID           string    `json:"tunnelId" firestore:"tunnelId"`
	DNSID              string    `json:"dnsId" firestore:"dnsId"`
	RouteID            string    `json:"routeId" firestore:"routeId"`
	PreviousSessionID  string    `json:"previousSessionId" firestore:"previousSessionId"`
	CleanupError       string    `json:"cleanupError" firestore:"cleanupError"`
	UncertainResources bool      `json:"uncertainResources" firestore:"uncertainResources"`
}
type demoOwnerRef struct {
	OwnerUserID        string    `json:"ownerUserId" firestore:"ownerUserId"`
	ActiveSessionID    string    `json:"activeSessionId" firestore:"activeSessionId"`
	PendingSessionID   string    `json:"pendingSessionId" firestore:"pendingSessionId"`
	OperationSessionID string    `json:"operationSessionId" firestore:"operationSessionId"`
	LastAdmissionAt    time.Time `json:"lastAdmissionAt" firestore:"lastAdmissionAt"`
}
type demoCapacity struct {
	InitializationVersion int `json:"initializationVersion" firestore:"initializationVersion"`
	Reservations          int `json:"reservations" firestore:"reservations"`
}

type DemoSessionStore struct{ db dal.DB }

func NewDemoSessionStore(db dal.DB) (*DemoSessionStore, error) {
	if db == nil {
		return nil, errors.New("DALgo database is required")
	}
	return &DemoSessionStore{db: db}, nil
}

func (s *DemoSessionStore) Begin(ctx context.Context, candidate demo4ovdb.Session, limit int) (result demo4ovdb.BeginResult, resultErr error) {
	if candidate.ID == "" || candidate.OwnerUserID == "" || candidate.SpaceID == "" || candidate.RequestID == "" || candidate.OriginTokenHash == "" || candidate.LocalPort < 1 || candidate.ExpiresAt.IsZero() || limit < 1 {
		return result, errors.New("invalid demo reservation")
	}
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		capacity := new(demoCapacity)
		capacityRecord := record.NewRecordWithData(globalKey(demoCapacityCollection, demoCapacityID), capacity)
		owner := new(demoOwnerRef)
		ownerRecord := record.NewRecordWithData(globalKey(demoOwnersCollection, candidate.OwnerUserID), owner)
		// Firestore requires every conditional read before the first write.
		if err := tx.Get(ctx, capacityRecord); err != nil {
			if record.IsNotFound(err) {
				return ErrCapacityUninitialized
			}
			return err
		}
		if capacity.InitializationVersion != 1 || capacity.Reservations < 0 {
			return ErrCapacityUninitialized
		}
		if err := tx.Get(ctx, ownerRecord); err != nil && !record.IsNotFound(err) {
			return err
		}
		var active *demo4ovdb.Session
		now := candidate.ExpiresAt.Add(-demo4ovdb.MaxLifetime)
		if owner.ActiveSessionID != "" {
			var err error
			active, err = getDemoSession(ctx, tx, owner.ActiveSessionID)
			if err != nil {
				return err
			}
			if active.RequestID == candidate.RequestID && active.LocalPort == candidate.LocalPort && active.OriginTokenHash == candidate.OriginTokenHash && active.State == demo4ovdb.SessionActive && active.ExpiresAt.After(now) {
				result = demo4ovdb.BeginResult{Session: *active, Replay: true}
				return nil
			}
		}
		if owner.OperationSessionID != "" || owner.PendingSessionID != "" {
			return demo4ovdb.ErrBusy
		}
		if !owner.LastAdmissionAt.IsZero() && now.Before(owner.LastAdmissionAt.Add(demo4ovdb.OwnerAdmissionInterval)) {
			return demo4ovdb.ErrRateLimited
		}
		if capacity.Reservations >= limit {
			return demo4ovdb.ErrCapacity
		}
		candidate.State = demo4ovdb.SessionPending
		if active != nil {
			candidate.PreviousSessionID = active.ID
		}
		capacity.Reservations++
		owner.OwnerUserID, owner.PendingSessionID, owner.OperationSessionID, owner.LastAdmissionAt = candidate.OwnerUserID, candidate.ID, candidate.ID, now
		if err := tx.Set(ctx, capacityRecord); err != nil {
			return err
		}
		if err := putDemoSession(ctx, tx, candidate); err != nil {
			return err
		}
		if err := tx.Set(ctx, ownerRecord); err != nil {
			return err
		}
		result = demo4ovdb.BeginResult{Session: candidate}
		return nil
	})
	return result, err
}

func (s *DemoSessionStore) PersistResources(ctx context.Context, ownerID, sessionID string, resources demo4ovdb.Resources) error {
	return s.updatePending(ctx, ownerID, sessionID, func(session *demo4ovdb.Session) error { session.Resources = resources; return nil })
}
func (s *DemoSessionStore) updatePending(ctx context.Context, ownerID, sessionID string, update func(*demo4ovdb.Session) error) error {
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		owner := new(demoOwnerRef)
		ownerRecord := record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)
		session, err := getDemoSession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if err = tx.Get(ctx, ownerRecord); err != nil {
			return err
		}
		if owner.OperationSessionID != sessionID || owner.PendingSessionID != sessionID || session.OwnerUserID != ownerID || session.State != demo4ovdb.SessionPending {
			return demo4ovdb.ErrBusy
		}
		if err = update(session); err != nil {
			return err
		}
		return putDemoSession(ctx, tx, *session)
	})
}

func (s *DemoSessionStore) LoadPending(ctx context.Context, ownerID, sessionID string) (out demo4ovdb.Session, resultErr error) {
	err := s.db.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		owner := new(demoOwnerRef)
		ownerRecord := record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)
		session, err := getDemoSession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if err = tx.Get(ctx, ownerRecord); err != nil {
			return err
		}
		if session.OwnerUserID != ownerID || owner.OperationSessionID != sessionID || session.State != demo4ovdb.SessionPending {
			return demo4ovdb.ErrBusy
		}
		out = *session
		return nil
	})
	if record.IsNotFound(err) {
		return out, demo4ovdb.ErrNotFound
	}
	return out, err
}

func (s *DemoSessionStore) Activate(ctx context.Context, ownerID, sessionID string) (active demo4ovdb.Session, previous *demo4ovdb.Session, resultErr error) {
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		owner := new(demoOwnerRef)
		ownerRecord := record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)
		candidate, err := getDemoSession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if err = tx.Get(ctx, ownerRecord); err != nil {
			return err
		}
		if candidate.OwnerUserID != ownerID || candidate.State != demo4ovdb.SessionPending || owner.OperationSessionID != sessionID || owner.PendingSessionID != sessionID {
			return demo4ovdb.ErrBusy
		}
		if candidate.PreviousSessionID != "" {
			previous, err = getDemoSession(ctx, tx, candidate.PreviousSessionID)
			if err != nil {
				return err
			}
		}
		candidate.State = demo4ovdb.SessionActive
		owner.ActiveSessionID, owner.PendingSessionID = sessionID, ""
		if previous == nil {
			owner.OperationSessionID = ""
		} else {
			previous.State = demo4ovdb.SessionCleanupPending
		}
		if err = putDemoSession(ctx, tx, *candidate); err != nil {
			return err
		}
		if previous != nil {
			if err = putDemoSession(ctx, tx, *previous); err != nil {
				return err
			}
		}
		if err = tx.Set(ctx, ownerRecord); err != nil {
			return err
		}
		active = *candidate
		return nil
	})
	return active, previous, err
}

func (s *DemoSessionStore) Active(ctx context.Context, ownerID, spaceID string, now time.Time) (*demo4ovdb.Session, error) {
	var out *demo4ovdb.Session
	err := s.db.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		owner := new(demoOwnerRef)
		if err := tx.Get(ctx, record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)); err != nil {
			return err
		}
		session, err := getDemoSession(ctx, tx, owner.ActiveSessionID)
		if err != nil {
			return err
		}
		if session.OwnerUserID != ownerID || session.SpaceID != spaceID || session.State != demo4ovdb.SessionActive || !now.Before(session.ExpiresAt) {
			return demo4ovdb.ErrNotFound
		}
		out = session
		return nil
	})
	if record.IsNotFound(err) {
		return nil, demo4ovdb.ErrNotFound
	}
	return out, err
}

func (s *DemoSessionStore) BeginEnd(ctx context.Context, ownerID, sessionID string) (out demo4ovdb.Session, resultErr error) {
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		owner := new(demoOwnerRef)
		ownerRecord := record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)
		session, err := getDemoSession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if err = tx.Get(ctx, ownerRecord); err != nil {
			return err
		}
		if session.OwnerUserID != ownerID || owner.ActiveSessionID != sessionID || owner.OperationSessionID != "" {
			return demo4ovdb.ErrNotFound
		}
		session.State, owner.OperationSessionID = demo4ovdb.SessionCleanupPending, sessionID
		if err = putDemoSession(ctx, tx, *session); err != nil {
			return err
		}
		if err = tx.Set(ctx, ownerRecord); err != nil {
			return err
		}
		out = *session
		return nil
	})
	if record.IsNotFound(err) {
		return out, demo4ovdb.ErrNotFound
	}
	return out, err
}

func (s *DemoSessionStore) BeginExpiredCleanup(ctx context.Context, sessionID string, now time.Time) (out demo4ovdb.Session, resultErr error) {
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		session, err := getDemoSession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		owner := new(demoOwnerRef)
		ownerRecord := record.NewRecordWithData(globalKey(demoOwnersCollection, session.OwnerUserID), owner)
		if err = tx.Get(ctx, ownerRecord); err != nil {
			return err
		}
		if now.Before(session.ExpiresAt) || session.State == demo4ovdb.SessionCleaned {
			return demo4ovdb.ErrNotFound
		}
		if session.UncertainResources {
			return demo4ovdb.ErrBusy
		}
		if owner.OperationSessionID != "" && owner.OperationSessionID != sessionID {
			return demo4ovdb.ErrBusy
		}
		session.State, owner.OperationSessionID = demo4ovdb.SessionCleanupPending, sessionID
		if owner.PendingSessionID == sessionID {
			owner.PendingSessionID = ""
		}
		if err = putDemoSession(ctx, tx, *session); err != nil {
			return err
		}
		if err = tx.Set(ctx, ownerRecord); err != nil {
			return err
		}
		out = *session
		return nil
	})
	if record.IsNotFound(err) {
		return out, demo4ovdb.ErrNotFound
	}
	return out, err
}

func (s *DemoSessionStore) MarkProvisionUncertain(ctx context.Context, ownerID, sessionID string, cause error) error {
	if cause == nil {
		return errors.New("uncertain provisioning cause is required")
	}
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		session, err := getDemoSession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		owner := new(demoOwnerRef)
		if err = tx.Get(ctx, record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)); err != nil {
			return err
		}
		if session.OwnerUserID != ownerID || owner.OperationSessionID != sessionID || session.State != demo4ovdb.SessionPending {
			return demo4ovdb.ErrBusy
		}
		session.UncertainResources, session.CleanupError = true, cause.Error()
		return putDemoSession(ctx, tx, *session)
	})
}

func (s *DemoSessionStore) ResolveUncertain(ctx context.Context, ownerID, sessionID string, resources demo4ovdb.Resources) error {
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		session, err := getDemoSession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		owner := new(demoOwnerRef)
		if err = tx.Get(ctx, record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)); err != nil {
			return err
		}
		if session.OwnerUserID != ownerID || owner.OperationSessionID != sessionID || session.State != demo4ovdb.SessionPending || !session.UncertainResources {
			return demo4ovdb.ErrBusy
		}
		session.Resources, session.UncertainResources = resources, false
		return putDemoSession(ctx, tx, *session)
	})
}

func (s *DemoSessionStore) CompleteCleanup(ctx context.Context, ownerID, sessionID string) error {
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		session, err := getDemoSession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		owner := new(demoOwnerRef)
		ownerRecord := record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)
		capacity := new(demoCapacity)
		capacityRecord := record.NewRecordWithData(globalKey(demoCapacityCollection, demoCapacityID), capacity)
		// Read all three records before writing the completed resource receipt.
		if err = tx.Get(ctx, ownerRecord); err != nil {
			return err
		}
		if err = tx.Get(ctx, capacityRecord); err != nil && !record.IsNotFound(err) {
			return err
		}
		if session.OwnerUserID != ownerID || owner.OperationSessionID != sessionID || session.UncertainResources || (session.State != demo4ovdb.SessionCleanupPending && session.State != demo4ovdb.SessionPending) {
			return demo4ovdb.ErrBusy
		}
		session.State, session.CleanupError = demo4ovdb.SessionCleaned, ""
		if owner.ActiveSessionID == sessionID {
			owner.ActiveSessionID = ""
		}
		if owner.PendingSessionID == sessionID {
			owner.PendingSessionID = ""
		}
		owner.OperationSessionID = ""
		if capacity.Reservations < 1 {
			return errors.New("demo capacity underflow")
		}
		capacity.Reservations--
		if err = putDemoSession(ctx, tx, *session); err != nil {
			return err
		}
		if err = tx.Set(ctx, ownerRecord); err != nil {
			return err
		}
		return tx.Set(ctx, capacityRecord)
	})
}

func (s *DemoSessionStore) CompleteReplacementCleanup(ctx context.Context, ownerID, operationID, previousID string) error {
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		owner := new(demoOwnerRef)
		ownerRecord := record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)
		operation, err := getDemoSession(ctx, tx, operationID)
		if err != nil {
			return err
		}
		previous, err := getDemoSession(ctx, tx, previousID)
		if err != nil {
			return err
		}
		capacity := new(demoCapacity)
		capacityRecord := record.NewRecordWithData(globalKey(demoCapacityCollection, demoCapacityID), capacity)
		// All documents are loaded before the first state transition write.
		if err = tx.Get(ctx, ownerRecord); err != nil {
			return err
		}
		if err = tx.Get(ctx, capacityRecord); err != nil && !record.IsNotFound(err) {
			return err
		}
		if owner.OperationSessionID != operationID || operation.PreviousSessionID != previousID || previous.OwnerUserID != ownerID || previous.State != demo4ovdb.SessionCleanupPending {
			return demo4ovdb.ErrBusy
		}
		if capacity.Reservations < 1 {
			return errors.New("demo capacity underflow")
		}
		previous.State, previous.CleanupError = demo4ovdb.SessionCleaned, ""
		owner.OperationSessionID = ""
		capacity.Reservations--
		if err = putDemoSession(ctx, tx, *previous); err != nil {
			return err
		}
		if err = tx.Set(ctx, ownerRecord); err != nil {
			return err
		}
		return tx.Set(ctx, capacityRecord)
	})
}

func (s *DemoSessionStore) RecordCleanupFailure(ctx context.Context, ownerID, sessionID string, cleanupErr error) error {
	if cleanupErr == nil {
		return nil
	}
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		session, err := getDemoSession(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		owner := new(demoOwnerRef)
		if err = tx.Get(ctx, record.NewRecordWithData(globalKey(demoOwnersCollection, ownerID), owner)); err != nil {
			return err
		}
		if session.OwnerUserID != ownerID || owner.OperationSessionID != sessionID {
			return demo4ovdb.ErrBusy
		}
		session.CleanupError = cleanupErr.Error()
		return putDemoSession(ctx, tx, *session)
	})
}

func (s *DemoSessionStore) Expired(ctx context.Context, now time.Time, limit int) ([]demo4ovdb.Session, error) {
	if limit < 1 {
		return nil, errors.New("positive demo expiry limit is required")
	}
	collection := dal.NewCollectionRef(demoSessionsCollection, "", globalRootKey())
	// Firestore needs a composite index on (state ASC, expiresAt ASC). Query
	// each eligible state before applying the shared limit: this avoids both
	// Firestore's incompatible `in` shape and cleaned rows starving the sweep.
	items := make([]demo4ovdb.Session, 0, limit)
	for _, state := range []demo4ovdb.SessionState{demo4ovdb.SessionPending, demo4ovdb.SessionActive, demo4ovdb.SessionCleanupPending} {
		remaining := limit - len(items)
		if remaining == 0 {
			break
		}
		query := dal.From(collection).NewQuery().WhereField("state", dal.Equal, string(state)).WhereField("expiresAt", dal.LessOrEqual, now).Limit(remaining).SelectIntoRecord(func() record.Record {
			return record.NewRecordWithData(record.NewIncompleteKey(demoSessionsCollection, reflect.String, globalRootKey()), new(demoSessionRecord))
		})
		records, err := dal.ExecuteQueryAndReadAllToRecords(ctx, query, s.db)
		if err != nil {
			return nil, err
		}
		for _, item := range records {
			stored, ok := item.Data().(*demoSessionRecord)
			if !ok || stored == nil {
				return nil, fmt.Errorf("invalid demo session query record %T", item.Data())
			}
			items = append(items, *sessionFromRecord(stored))
		}
	}
	return items, nil
}

func getDemoSession(ctx context.Context, getter dal.ReadSession, id string) (*demo4ovdb.Session, error) {
	stored := new(demoSessionRecord)
	if err := getter.Get(ctx, record.NewRecordWithData(globalKey(demoSessionsCollection, id), stored)); err != nil {
		return nil, err
	}
	return sessionFromRecord(stored), nil
}
func sessionFromRecord(stored *demoSessionRecord) *demo4ovdb.Session {
	return &demo4ovdb.Session{ID: stored.ID, OwnerUserID: stored.OwnerUserID, SpaceID: stored.SpaceID, RequestID: stored.RequestID, OriginTokenHash: stored.OriginTokenHash, ProxyURL: stored.ProxyURL, ExpiresAt: stored.ExpiresAt, LocalPort: stored.LocalPort, State: demo4ovdb.SessionState(stored.State), Resources: demo4ovdb.Resources{TunnelID: stored.TunnelID, DNSID: stored.DNSID, RouteID: stored.RouteID}, PreviousSessionID: stored.PreviousSessionID, CleanupError: stored.CleanupError, UncertainResources: stored.UncertainResources}
}
func putDemoSession(ctx context.Context, tx dal.ReadwriteTransaction, session demo4ovdb.Session) error {
	stored := demoSessionRecord{ID: session.ID, OwnerUserID: session.OwnerUserID, SpaceID: session.SpaceID, RequestID: session.RequestID, OriginTokenHash: session.OriginTokenHash, ProxyURL: session.ProxyURL, ExpiresAt: session.ExpiresAt, LocalPort: session.LocalPort, State: string(session.State), TunnelID: session.Resources.TunnelID, DNSID: session.Resources.DNSID, RouteID: session.Resources.RouteID, PreviousSessionID: session.PreviousSessionID, CleanupError: session.CleanupError, UncertainResources: session.UncertainResources}
	return tx.Set(ctx, record.NewRecordWithData(globalKey(demoSessionsCollection, session.ID), &stored))
}
