package connect4ovdb

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/autosave4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

const sessionsCollection = "connectionSessions"

// MembershipChecker resolves Space admin and member roles inside a DALgo read session.
type MembershipChecker interface {
	IsSpaceAdmin(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error)
	IsSpaceMember(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error)
}

// DALStore implements Store on top of the host's DALgo database and Space
// membership checker.
type DALStore struct {
	getDB      autosave4ovdb.DBGetter
	membership MembershipChecker
}

// NewDALStore creates a DALgo-backed Store for connect4ovdb.
func NewDALStore(getDB autosave4ovdb.DBGetter, membership MembershipChecker) (*DALStore, error) {
	if getDB == nil {
		return nil, errors.New("database getter is required")
	}
	if membership == nil {
		return nil, errors.New("membership checker is required")
	}
	return &DALStore{getDB: getDB, membership: membership}, nil
}

func sessionKey(id string) *record.Key {
	return record.NewKeyWithParentAndID(record.NewKeyWithID("ext", string(const4ovdb.ExtensionID)), sessionsCollection, id)
}

func (s *DALStore) CreateSession(ctx context.Context, session *Session) error {
	db, err := s.getDB(ctx)
	if err != nil {
		return err
	}
	return db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		key := sessionKey(session.ID)
		existing := new(Session)
		if err := tx.Get(ctx, record.NewRecordWithData(key, existing)); err == nil {
			return fmt.Errorf("connection session %q already exists", session.ID)
		} else if !record.IsNotFound(err) {
			return err
		}
		return tx.Set(ctx, record.NewRecordWithData(key, session))
	})
}

func (s *DALStore) DeleteExpiredSession(ctx context.Context, id string, now time.Time) (time.Duration, error) {
	db, err := s.getDB(ctx)
	if err != nil {
		return 0, err
	}
	var requeueAfter time.Duration
	err = db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		requeueAfter = 0
		key := sessionKey(id)
		sess := new(Session)
		rec := record.NewRecordWithData(key, sess)
		if err := tx.Get(ctx, rec); err != nil {
			if record.IsNotFound(err) {
				return nil
			}
			return err
		}
		if sess.Operation != SessionOperation {
			return nil
		}
		if now.Before(sess.ExpiresAt) {
			requeueAfter = sess.ExpiresAt.Sub(now) + SessionCleanupRequeueMargin
			return nil
		}
		return tx.Delete(ctx, key)
	})
	return requeueAfter, err
}

func (s *DALStore) ConsumeSession(ctx context.Context, id string, nonceHash []byte, userID string, now time.Time) (*Session, string, error) {
	db, err := s.getDB(ctx)
	if err != nil {
		return nil, "", err
	}
	var consumed *Session
	var spaceType string
	err = db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		key := sessionKey(id)
		sess := new(Session)
		rec := record.NewRecordWithData(key, sess)
		if err := tx.Get(ctx, rec); err != nil {
			if record.IsNotFound(err) {
				return reasonExpired("connection session was not found or expired")
			}
			return err
		}
		if sess.Operation != SessionOperation || sess.ConsumedAt != nil || !now.Before(sess.ExpiresAt) || !NonceHashMatches(sess.NonceHash, nonceHash) {
			return reasonExpired("connection session has expired or was already used")
		}
		if sess.UserID != userID {
			return reasonDifferentAccount()
		}
		isAdmin, err := s.membership.IsSpaceAdmin(ctx, tx, coretypes.SpaceID(sess.SpaceID), userID)
		if err != nil {
			return err
		}
		if !isAdmin {
			return fmt.Errorf("%w: only Space admins can connect a repository", facade.ErrForbidden)
		}
		spaceEntry := dbo4spaceus.NewSpaceEntry(coretypes.SpaceID(sess.SpaceID))
		if err := tx.Get(ctx, spaceEntry.Record); err != nil && !record.IsNotFound(err) {
			return err
		} else if err == nil && spaceEntry.Data != nil {
			spaceType = string(spaceEntry.Data.Type)
		}
		consumedAt := now
		sess.ConsumedAt = &consumedAt
		if err := tx.Set(ctx, rec); err != nil {
			return err
		}
		cp := *sess
		cp.NonceHash = append([]byte(nil), sess.NonceHash...)
		consumed = &cp
		return nil
	})
	return consumed, spaceType, err
}

func (s *DALStore) CompleteSession(ctx context.Context, id string, completedAt, expiresAt time.Time, githubUserID int64, installations []InstallationInfo, candidates []RepoCandidate, sawPublic bool) error {
	db, err := s.getDB(ctx)
	if err != nil {
		return err
	}
	return db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		key := sessionKey(id)
		sess := new(Session)
		rec := record.NewRecordWithData(key, sess)
		if err := tx.Get(ctx, rec); err != nil {
			if record.IsNotFound(err) {
				return reasonExpired("connection session was not found")
			}
			return err
		}
		t := completedAt
		sess.CompletedAt = &t
		sess.ExpiresAt = expiresAt
		sess.GitHubUserID = githubUserID
		sess.Installations = append([]InstallationInfo(nil), installations...)
		sess.Candidates = append([]RepoCandidate(nil), candidates...)
		sess.SawPublicRepo = sawPublic
		return tx.Set(ctx, rec)
	})
}

func (s *DALStore) GetSession(ctx context.Context, id string) (*Session, error) {
	db, err := s.getDB(ctx)
	if err != nil {
		return nil, err
	}
	sess := new(Session)
	if err := db.Get(ctx, record.NewRecordWithData(sessionKey(id), sess)); err != nil {
		if record.IsNotFound(err) {
			return nil, ErrSessionNotFound
		}
		return nil, err
	}
	return sess, nil
}

func (s *DALStore) ChooseRepo(ctx context.Context, spaceID, sessionID, userID string, repositoryID int64, now time.Time) (*dbo4ovdb.GitHubGrantDbo, error) {
	db, err := s.getDB(ctx)
	if err != nil {
		return nil, err
	}
	var outGrant *dbo4ovdb.GitHubGrantDbo
	err = db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		sessKey := sessionKey(sessionID)
		sess := new(Session)
		sessRec := record.NewRecordWithData(sessKey, sess)
		if err := tx.Get(ctx, sessRec); err != nil {
			if record.IsNotFound(err) {
				if err := s.requireAdminTx(ctx, tx, spaceID, userID); err != nil {
					return err
				}
				return reasonExpired("connection session was not found or expired")
			}
			return err
		}
		if sess.Operation != SessionOperation || sess.SpaceID != spaceID {
			if err := s.requireAdminTx(ctx, tx, spaceID, userID); err != nil {
				return err
			}
			return reasonExpired("connection session does not match this Space")
		}
		if sess.UserID != userID {
			return reasonDifferentAccount()
		}
		if err := s.requireAdminTx(ctx, tx, spaceID, userID); err != nil {
			return err
		}
		if sess.CompletedAt == nil || !now.Before(sess.ExpiresAt) {
			return reasonExpired("connection session has expired; start connecting again")
		}

		if sess.ChosenAt != nil {
			if sess.ChosenRepositoryID != repositoryID {
				return reasonExpired("connection session was already used")
			}
			grantEntry := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(spaceID))
			if err := tx.Get(ctx, grantEntry.Record); err != nil {
				if record.IsNotFound(err) {
					return reasonExpired("connection session was already used")
				}
				return err
			}
			// Idempotent retry by the same user for the same repository: keep the
			// existing grant if it is still autoSave with that repositoryID so an
			// in-flight first save is not clobbered; otherwise the session is spent.
			if grantEntry.Data.AutoSave &&
				grantEntry.Data.Status != dbo4ovdb.GitHubGrantStatusRevoked &&
				grantEntry.Data.RepositoryID == repositoryID {
				cp := *grantEntry.Data
				outGrant = &cp
				return nil
			}
			return reasonExpired("connection session was already used")
		}

		var candidate *RepoCandidate
		for i := range sess.Candidates {
			if sess.Candidates[i].RepositoryID == repositoryID {
				candidate = &sess.Candidates[i]
				break
			}
		}
		if candidate == nil {
			return reasonNoAccess("that repository is not available to connect")
		}

		grantEntry := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(spaceID))
		grantExists := true
		if err := tx.Get(ctx, grantEntry.Record); err != nil {
			if record.IsNotFound(err) {
				grantExists = false
			} else {
				return err
			}
		}

		if !grantExists {
			grantEntry.Data.CreatedAt = now
			grantEntry.Data.CreatedBy = userID
		}
		branch := candidate.DefaultBranch
		if branch == "" {
			branch = DefaultBranch
		}
		grantEntry.Data.UpdatedAt = now
		grantEntry.Data.UpdatedBy = userID
		grantEntry.Data.InstallationID = candidate.InstallationID
		grantEntry.Data.Repo = candidate.FullName
		grantEntry.Data.RepositoryID = candidate.RepositoryID
		grantEntry.Data.OwnerID = candidate.OwnerID
		grantEntry.Data.Branch = branch
		grantEntry.Data.Status = dbo4ovdb.GitHubGrantStatusActive
		grantEntry.Data.LastFailure = ""
		grantEntry.Data.AutoSave = true
		grantEntry.Data.LastSavedAt = time.Time{}
		grantEntry.Data.LastCommit = ""

		if err := grantEntry.Data.Validate(); err != nil {
			return fmt.Errorf("invalid GitHub grant: %w", err)
		}

		chosenAt := now
		sess.ChosenAt = &chosenAt
		sess.ChosenRepositoryID = candidate.RepositoryID
		// Drop repository and installation lists once a choice is recorded.
		sess.Candidates = nil
		sess.Installations = nil
		sess.GitHubUserID = 0
		sess.SawPublicRepo = false
		if err := tx.Set(ctx, sessRec); err != nil {
			return err
		}
		if err := tx.Set(ctx, grantEntry.Record); err != nil {
			return err
		}
		// The whole Space waits to be saved from the moment it is connected, so the
		// first save is not lost when its task cannot be queued.
		everything := &autosave4ovdb.PendingRecord{
			Path:      autosave4ovdb.WildcardPath,
			Version:   fmt.Sprintf("connected-%d", now.UnixNano()),
			ChangedAt: now,
		}
		if err := tx.Set(ctx, record.NewRecordWithData(autosave4ovdb.PendingKey(spaceID, autosave4ovdb.WildcardPath), everything)); err != nil {
			return err
		}
		cp := *grantEntry.Data
		outGrant = &cp
		return nil
	})
	return outGrant, err
}

func (s *DALStore) StopSaving(ctx context.Context, spaceID, userID string, now time.Time) error {
	db, err := s.getDB(ctx)
	if err != nil {
		return err
	}
	return db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		if err := s.requireAdminTx(ctx, tx, spaceID, userID); err != nil {
			return err
		}
		grantEntry := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(spaceID))
		if err := tx.Get(ctx, grantEntry.Record); err != nil {
			if record.IsNotFound(err) {
				return nil
			}
			return err
		}
		if !grantEntry.Data.AutoSave && grantEntry.Data.Status == dbo4ovdb.GitHubGrantStatusRevoked {
			return nil
		}
		grantEntry.Data.AutoSave = false
		grantEntry.Data.Status = dbo4ovdb.GitHubGrantStatusRevoked
		grantEntry.Data.UpdatedAt = now
		grantEntry.Data.UpdatedBy = userID
		return tx.Set(ctx, grantEntry.Record)
	})
}

func (s *DALStore) GetStatusData(ctx context.Context, spaceID, userID string) (*dbo4ovdb.GitHubGrantDbo, bool, bool, error) {
	db, err := s.getDB(ctx)
	if err != nil {
		return nil, false, false, err
	}
	var grant *dbo4ovdb.GitHubGrantDbo
	var isMember, isAdmin bool
	err = db.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		sid := coretypes.SpaceID(spaceID)
		admin, err := s.membership.IsSpaceAdmin(ctx, tx, sid, userID)
		if err != nil {
			return err
		}
		member := admin
		if !member {
			member, err = s.membership.IsSpaceMember(ctx, tx, sid, userID)
			if err != nil {
				return err
			}
		}
		if !member {
			return fmt.Errorf("%w: only Space members can view repository saving status", facade.ErrForbidden)
		}
		isAdmin = admin
		isMember = member

		grantEntry := dal4ovdb.NewGitHubGrantEntry(sid)
		if err := tx.Get(ctx, grantEntry.Record); err != nil {
			if record.IsNotFound(err) {
				return nil
			}
			return err
		}
		cp := *grantEntry.Data
		grant = &cp
		return nil
	})
	return grant, isMember, isAdmin, err
}

func (s *DALStore) IsSpaceAdmin(ctx context.Context, spaceID, userID string) (bool, error) {
	db, err := s.getDB(ctx)
	if err != nil {
		return false, err
	}
	var admin bool
	err = db.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		var checkErr error
		admin, checkErr = s.membership.IsSpaceAdmin(ctx, tx, coretypes.SpaceID(spaceID), userID)
		return checkErr
	})
	return admin, err
}

func (s *DALStore) HasWaitingRecord(ctx context.Context, spaceID string) (bool, error) {
	db, err := s.getDB(ctx)
	if err != nil {
		return false, err
	}
	ovdbKey := dbo4spaceus.NewSpaceModuleKey(coretypes.SpaceID(spaceID), const4ovdb.ExtensionID)
	collRef := dal.NewCollectionRef(autosave4ovdb.PendingCollection, "", ovdbKey)
	q := dal.From(collRef).NewQuery().Limit(1).SelectKeysOnly(reflect.String)
	recs, err := dal.ExecuteQueryAndReadAllToRecords(ctx, q, db)
	if err != nil {
		return false, err
	}
	return len(recs) > 0, nil
}

func (s *DALStore) requireAdminTx(ctx context.Context, tx dal.ReadSession, spaceID, userID string) error {
	isAdmin, err := s.membership.IsSpaceAdmin(ctx, tx, coretypes.SpaceID(spaceID), userID)
	if err != nil {
		return err
	}
	if !isAdmin {
		return fmt.Errorf("%w: only Space admins can manage repository saving", facade.ErrForbidden)
	}
	return nil
}

var _ Store = (*DALStore)(nil)
