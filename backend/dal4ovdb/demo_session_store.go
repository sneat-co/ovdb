package dal4ovdb

import (
	"context"
	"errors"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/demo4ovdb"
)

const (
	demoSessionsCollection = "ovdbDemoSessions"
	demoOwnersCollection   = "ovdbDemoSessionOwners"
	demoCapacityCollection = "ovdbDemoSessionCapacity"
	demoCapacityID         = "active"
)

// demoSessionRecord intentionally excludes OriginToken and TunnelToken. Those
// are response-body-only credentials and must never enter Firestore.
type demoSessionRecord struct {
	ID          string     `firestore:"id"`
	OwnerUserID string     `firestore:"ownerUserId"`
	SpaceID     string     `firestore:"spaceId"`
	RequestID   string     `firestore:"requestId"`
	ExpiresAt   time.Time  `firestore:"expiresAt"`
	EndedAt     *time.Time `firestore:"endedAt,omitempty"`
}
type demoOwnerRef struct {
	OwnerUserID string `firestore:"ownerUserId"`
	SessionID   string `firestore:"sessionId"`
}
type demoCapacity struct {
	Active int `firestore:"active"`
}

type DemoSessionStore struct{ db dal.DB }

func NewDemoSessionStore(db dal.DB) (*DemoSessionStore, error) {
	if db == nil {
		return nil, errors.New("DALgo database is required")
	}
	return &DemoSessionStore{db: db}, nil
}
func (s *DemoSessionStore) Reserve(ctx context.Context, candidate demo4ovdb.Session, limit int) (*demo4ovdb.Session, error) {
	var replaced *demo4ovdb.Session
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		ref := new(demoOwnerRef)
		refRecord := record.NewRecordWithData(record.NewKeyWithID(demoOwnersCollection, candidate.OwnerUserID), ref)
		if err := tx.Get(ctx, refRecord); err == nil && ref.SessionID != "" {
			prior, err := getDemoSession(ctx, tx, ref.SessionID)
			if err != nil {
				return err
			}
			if prior.EndedAt == nil {
				ended := candidate.ExpiresAt
				prior.EndedAt = &ended
				if err = putDemoSession(ctx, tx, *prior); err != nil {
					return err
				}
				replaced = prior
			}
		} else if !record.IsNotFound(err) {
			return err
		}
		capacity := new(demoCapacity)
		capacityRecord := record.NewRecordWithData(record.NewKeyWithID(demoCapacityCollection, demoCapacityID), capacity)
		if err := tx.Get(ctx, capacityRecord); err != nil && !record.IsNotFound(err) {
			return err
		}
		if replaced == nil && capacity.Active >= limit {
			return demo4ovdb.ErrCapacity
		}
		if replaced == nil {
			capacity.Active++
		}
		if err := tx.Set(ctx, capacityRecord); err != nil {
			return err
		}
		if err := putDemoSession(ctx, tx, candidate); err != nil {
			return err
		}
		ref.OwnerUserID, ref.SessionID = candidate.OwnerUserID, candidate.ID
		return tx.Set(ctx, refRecord)
	})
	return replaced, err
}
func (s *DemoSessionStore) Active(ctx context.Context, owner, space string) (*demo4ovdb.Session, error) {
	var out *demo4ovdb.Session
	err := s.db.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		ref := new(demoOwnerRef)
		if err := tx.Get(ctx, record.NewRecordWithData(record.NewKeyWithID(demoOwnersCollection, owner), ref)); err != nil {
			return err
		}
		session, err := getDemoSession(ctx, tx, ref.SessionID)
		if err != nil {
			return err
		}
		if session.OwnerUserID != owner || session.SpaceID != space || session.EndedAt != nil || !time.Now().UTC().Before(session.ExpiresAt) {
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
func (s *DemoSessionStore) End(ctx context.Context, owner, id string, at time.Time) (*demo4ovdb.Session, error) {
	var out *demo4ovdb.Session
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		session, err := getDemoSession(ctx, tx, id)
		if err != nil {
			return err
		}
		if session.OwnerUserID != owner {
			return demo4ovdb.ErrNotFound
		}
		if session.EndedAt == nil {
			session.EndedAt = &at
			if err = putDemoSession(ctx, tx, *session); err != nil {
				return err
			}
			capacity := new(demoCapacity)
			capacityRecord := record.NewRecordWithData(record.NewKeyWithID(demoCapacityCollection, demoCapacityID), capacity)
			if err = tx.Get(ctx, capacityRecord); err != nil && !record.IsNotFound(err) {
				return err
			}
			if capacity.Active > 0 {
				capacity.Active--
			}
			if err = tx.Set(ctx, capacityRecord); err != nil {
				return err
			}
		}
		out = session
		return nil
	})
	if record.IsNotFound(err) {
		return nil, demo4ovdb.ErrNotFound
	}
	return out, err
}
func getDemoSession(ctx context.Context, getter dal.ReadSession, id string) (*demo4ovdb.Session, error) {
	stored := new(demoSessionRecord)
	if err := getter.Get(ctx, record.NewRecordWithData(record.NewKeyWithID(demoSessionsCollection, id), stored)); err != nil {
		return nil, err
	}
	return &demo4ovdb.Session{ID: stored.ID, OwnerUserID: stored.OwnerUserID, SpaceID: stored.SpaceID, RequestID: stored.RequestID, ExpiresAt: stored.ExpiresAt, EndedAt: stored.EndedAt}, nil
}
func putDemoSession(ctx context.Context, tx dal.ReadwriteTransaction, session demo4ovdb.Session) error {
	stored := demoSessionRecord{ID: session.ID, OwnerUserID: session.OwnerUserID, SpaceID: session.SpaceID, RequestID: session.RequestID, ExpiresAt: session.ExpiresAt, EndedAt: session.EndedAt}
	return tx.Set(ctx, record.NewRecordWithData(record.NewKeyWithID(demoSessionsCollection, session.ID), &stored))
}
