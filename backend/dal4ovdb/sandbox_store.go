package dal4ovdb

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/sandbox4ovdb"
)

const (
	sandboxCollection         = "writableSandboxes"
	sandboxOwnersCollection   = "writableSandboxOwners"
	sandboxCapacityCollection = "writableSandboxCapacity"
	sandboxCapacityID         = "active"
)

// sandboxRecord stores branch identifiers and byte measurements only;
// Neon connection URIs/passwords are never persisted in the user database.
type sandboxRecord struct {
	ID                     string           `json:"id" firestore:"id"`
	OwnerUserID            string           `json:"ownerUserId" firestore:"ownerUserId"`
	SpaceID                string           `json:"spaceId" firestore:"spaceId"`
	DatasetID              string           `json:"datasetId" firestore:"datasetId"`
	RequestID              string           `json:"requestId" firestore:"requestId"`
	BranchName             string           `json:"branchName" firestore:"branchName"`
	ProjectID              string           `json:"projectId" firestore:"projectId"`
	BranchID               string           `json:"branchId" firestore:"branchId"`
	EndpointID             string           `json:"endpointId" firestore:"endpointId"`
	SampleDatabaseBytes    int64            `json:"sampleDatabaseBytes" firestore:"sampleDatabaseBytes"`
	BranchLogicalBytes     int64            `json:"branchLogicalBytes" firestore:"branchLogicalBytes"`
	SampleGrowthLimitBytes int64            `json:"sampleGrowthLimitBytes" firestore:"sampleGrowthLimitBytes"`
	DatabaseSizes          map[string]int64 `json:"databaseSizes" firestore:"databaseSizes"`
	State                  string           `json:"state" firestore:"state"`
	CreatedAt              time.Time        `json:"createdAt" firestore:"createdAt"`
	LastActivityAt         time.Time        `json:"lastActivityAt" firestore:"lastActivityAt"`
	CleanupError           string           `json:"cleanupError" firestore:"cleanupError"`
}

type sandboxOwnerRecord struct {
	OwnerUserID     string    `json:"ownerUserId" firestore:"ownerUserId"`
	SandboxID       string    `json:"sandboxId" firestore:"sandboxId"`
	RequestID       string    `json:"requestId" firestore:"requestId"`
	QueryLeaseID    string    `json:"queryLeaseId" firestore:"queryLeaseId"`
	QueryLeaseUntil time.Time `json:"queryLeaseUntil" firestore:"queryLeaseUntil"`
}

type sandboxCapacityRecord struct {
	InitializationVersion int `json:"initializationVersion" firestore:"initializationVersion"`
	Reservations          int `json:"reservations" firestore:"reservations"`
}

type SandboxStore struct{ db dal.DB }

func NewSandboxStore(db dal.DB) (*SandboxStore, error) {
	if db == nil {
		return nil, errors.New("DALgo database is required")
	}
	return &SandboxStore{db: db}, nil
}

func (s *SandboxStore) Reserve(ctx context.Context, candidate sandbox4ovdb.Sandbox, limit int) (sandbox4ovdb.Sandbox, bool, error) {
	if candidate.ID == "" || candidate.OwnerUserID == "" || candidate.RequestID == "" || candidate.BranchName == "" || limit < 1 {
		return sandbox4ovdb.Sandbox{}, false, errors.New("invalid writable sandbox reservation")
	}
	var result sandbox4ovdb.Sandbox
	var replay bool
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		capacity := new(sandboxCapacityRecord)
		capacityRecord := record.NewRecordWithData(globalKey(sandboxCapacityCollection, sandboxCapacityID), capacity)
		owner := new(sandboxOwnerRecord)
		ownerRecord := record.NewRecordWithData(globalKey(sandboxOwnersCollection, candidate.OwnerUserID), owner)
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
		if owner.SandboxID != "" {
			existing, err := getSandbox(ctx, tx, owner.SandboxID)
			if err != nil {
				return err
			}
			if owner.RequestID == candidate.RequestID && existing.DatasetID == candidate.DatasetID {
				result, replay = *sandboxFromRecord(existing), true
				return nil
			}
			return sandbox4ovdb.ErrSandboxExists
		}
		if capacity.Reservations >= limit {
			return sandbox4ovdb.ErrSandboxBusy
		}
		capacity.Reservations++
		owner.OwnerUserID, owner.SandboxID, owner.RequestID = candidate.OwnerUserID, candidate.ID, candidate.RequestID
		if err := tx.Set(ctx, capacityRecord); err != nil {
			return err
		}
		if err := putSandbox(ctx, tx, candidate); err != nil {
			return err
		}
		if err := tx.Set(ctx, ownerRecord); err != nil {
			return err
		}
		result = candidate
		return nil
	})
	return result, replay, err
}

func (s *SandboxStore) PersistBranchResources(ctx context.Context, ownerID, id, projectID, branchID, endpointID string, logicalBytes int64) error {
	if projectID == "" || branchID == "" || endpointID == "" || logicalBytes < 0 {
		return errors.New("neon child branch resources are incomplete")
	}
	return s.update(ctx, ownerID, id, func(stored *sandboxRecord) error {
		if stored.ProjectID != "" && stored.ProjectID != projectID || stored.BranchID != "" && stored.BranchID != branchID || stored.EndpointID != "" && stored.EndpointID != endpointID {
			return sandbox4ovdb.ErrSandboxBusy
		}
		stored.ProjectID, stored.BranchID, stored.EndpointID, stored.BranchLogicalBytes = projectID, branchID, endpointID, logicalBytes
		return nil
	})
}

func (s *SandboxStore) MarkUncertain(ctx context.Context, ownerID, id, cause string) error {
	return s.update(ctx, ownerID, id, func(stored *sandboxRecord) error {
		stored.State = string(sandbox4ovdb.StateUncertain)
		stored.CleanupError = cause
		return nil
	})
}

func (s *SandboxStore) ActivateBranch(ctx context.Context, ownerID, id string, sizes map[string]int64, total, growthLimit int64) error {
	if len(sizes) == 0 || total <= 0 || growthLimit < total {
		return errors.New("invalid sample database byte baseline")
	}
	return s.update(ctx, ownerID, id, func(stored *sandboxRecord) error {
		if stored.State != string(sandbox4ovdb.StatePending) && stored.State != string(sandbox4ovdb.StateUncertain) {
			return sandbox4ovdb.ErrSandboxBusy
		}
		if stored.ProjectID == "" || stored.BranchID == "" || stored.EndpointID == "" || stored.BranchLogicalBytes < 0 {
			return errors.New("cannot activate an incomplete Neon child branch")
		}
		stored.State = string(sandbox4ovdb.StateActive)
		stored.DatabaseSizes = make(map[string]int64, len(sizes))
		for db, bytes := range sizes {
			stored.DatabaseSizes[db] = bytes
		}
		stored.SampleDatabaseBytes, stored.SampleGrowthLimitBytes = total, growthLimit
		stored.CleanupError = ""
		return nil
	})
}

func (s *SandboxStore) LoadOwner(ctx context.Context, ownerID string) (sandbox4ovdb.Sandbox, error) {
	var result sandbox4ovdb.Sandbox
	err := s.db.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		owner := new(sandboxOwnerRecord)
		if err := tx.Get(ctx, record.NewRecordWithData(globalKey(sandboxOwnersCollection, ownerID), owner)); err != nil {
			return err
		}
		stored, err := getSandbox(ctx, tx, owner.SandboxID)
		if err != nil {
			return err
		}
		if stored.OwnerUserID != ownerID {
			return sandbox4ovdb.ErrSandboxGone
		}
		result = *sandboxFromRecord(stored)
		return nil
	})
	if record.IsNotFound(err) {
		return sandbox4ovdb.Sandbox{}, sandbox4ovdb.ErrSandboxGone
	}
	return result, err
}

func (s *SandboxStore) Touch(ctx context.Context, id string, now time.Time) error {
	return s.updateByID(ctx, id, func(stored *sandboxRecord) error {
		if stored.State != string(sandbox4ovdb.StateActive) {
			return sandbox4ovdb.ErrSandboxGone
		}
		if now.After(stored.LastActivityAt) {
			stored.LastActivityAt = now
		}
		return nil
	})
}

func (s *SandboxStore) BeginQuery(ctx context.Context, ownerID, id, leaseID string, now time.Time, ttl time.Duration) error {
	if ownerID == "" || id == "" || leaseID == "" || ttl <= 0 {
		return errors.New("invalid sandbox query lease")
	}
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		stored, err := getSandbox(ctx, tx, id)
		if err != nil {
			return err
		}
		owner := new(sandboxOwnerRecord)
		ownerRef := record.NewRecordWithData(globalKey(sandboxOwnersCollection, ownerID), owner)
		if err = tx.Get(ctx, ownerRef); err != nil {
			return err
		}
		if stored.OwnerUserID != ownerID || owner.SandboxID != id || stored.State != string(sandbox4ovdb.StateActive) {
			return sandbox4ovdb.ErrSandboxGone
		}
		if owner.QueryLeaseID != "" && owner.QueryLeaseUntil.After(now) {
			return sandbox4ovdb.ErrSandboxBusy
		}
		owner.QueryLeaseID, owner.QueryLeaseUntil = leaseID, now.Add(ttl)
		return tx.Set(ctx, ownerRef)
	})
}

func (s *SandboxStore) EndQuery(ctx context.Context, ownerID, id, leaseID string) error {
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		owner := new(sandboxOwnerRecord)
		ownerRef := record.NewRecordWithData(globalKey(sandboxOwnersCollection, ownerID), owner)
		stored, err := getSandbox(ctx, tx, id)
		if err != nil {
			return err
		}
		if err = tx.Get(ctx, ownerRef); err != nil {
			return err
		}
		if stored.OwnerUserID != ownerID || owner.SandboxID != id || owner.QueryLeaseID != leaseID {
			return sandbox4ovdb.ErrSandboxBusy
		}
		owner.QueryLeaseID, owner.QueryLeaseUntil = "", time.Time{}
		return tx.Set(ctx, ownerRef)
	})
}

func (s *SandboxStore) BeginDelete(ctx context.Context, ownerID, id string) (sandbox4ovdb.Sandbox, error) {
	var result sandbox4ovdb.Sandbox
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		stored, err := getSandbox(ctx, tx, id)
		if err != nil {
			return err
		}
		owner := new(sandboxOwnerRecord)
		if err = tx.Get(ctx, record.NewRecordWithData(globalKey(sandboxOwnersCollection, ownerID), owner)); err != nil {
			return err
		}
		if stored.OwnerUserID != ownerID || owner.SandboxID != id {
			return sandbox4ovdb.ErrSandboxGone
		}
		if owner.QueryLeaseID != "" && owner.QueryLeaseUntil.After(time.Now().UTC()) {
			return sandbox4ovdb.ErrSandboxBusy
		}
		if stored.State == string(sandbox4ovdb.StateDeleting) {
			result = *sandboxFromRecord(stored)
			return nil
		}
		stored.State = string(sandbox4ovdb.StateDeleting)
		result = *sandboxFromRecord(stored)
		return tx.Set(ctx, record.NewRecordWithData(globalKey(sandboxCollection, id), stored))
	})
	return result, err
}

func (s *SandboxStore) CompleteDelete(ctx context.Context, ownerID, id string) error {
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		stored, err := getSandbox(ctx, tx, id)
		if err != nil && !record.IsNotFound(err) {
			return err
		}
		owner := new(sandboxOwnerRecord)
		ownerRef := record.NewRecordWithData(globalKey(sandboxOwnersCollection, ownerID), owner)
		if err = tx.Get(ctx, ownerRef); err != nil && !record.IsNotFound(err) {
			return err
		}
		if owner.SandboxID != "" && owner.SandboxID != id {
			return sandbox4ovdb.ErrSandboxBusy
		}
		capacity := new(sandboxCapacityRecord)
		capacityRef := record.NewRecordWithData(globalKey(sandboxCapacityCollection, sandboxCapacityID), capacity)
		if err = tx.Get(ctx, capacityRef); err != nil && !record.IsNotFound(err) {
			return err
		}
		if record.IsNotFound(err) && stored == nil {
			return nil
		}
		if err = tx.Delete(ctx, globalKey(sandboxCollection, id)); err != nil {
			return err
		}
		if owner.SandboxID == id {
			if err = tx.Delete(ctx, globalKey(sandboxOwnersCollection, ownerID)); err != nil {
				return err
			}
			if capacity.Reservations > 0 {
				capacity.Reservations--
			}
		}
		return tx.Set(ctx, capacityRef)
	})
}

func (s *SandboxStore) RecordCleanupFailure(ctx context.Context, ownerID, id string, cleanupErr error) error {
	message := "cleanup failed"
	if cleanupErr != nil {
		message = cleanupErr.Error()
	}
	return s.update(ctx, ownerID, id, func(stored *sandboxRecord) error {
		stored.State = string(sandbox4ovdb.StateDeleting)
		stored.CleanupError = message
		return nil
	})
}

func (s *SandboxStore) Expired(ctx context.Context, cutoff, initializationCutoff time.Time, limit int) ([]sandbox4ovdb.Sandbox, error) {
	if limit < 1 {
		return nil, errors.New("positive sandbox expiry limit is required")
	}
	// Scan at most the hard global capacity. A recently created pending branch
	// can hide an accepted Neon POST whose response was lost, so include rows by
	// CreatedAt and apply state-specific idle windows in process.
	query := dal.From(dal.NewCollectionRef(sandboxCollection, "", globalRootKey())).NewQuery().WhereField("createdAt", dal.LessOrEqual, initializationCutoff).Limit(1000).SelectIntoRecord(func() record.Record {
		return record.NewRecordWithData(record.NewIncompleteKey(sandboxCollection, reflect.String, globalRootKey()), new(sandboxRecord))
	})
	items, err := dal.ExecuteQueryAndReadAllToRecords(ctx, query, s.db)
	if err != nil {
		return nil, err
	}
	result := make([]sandbox4ovdb.Sandbox, 0, len(items))
	for _, item := range items {
		stored, ok := item.Data().(*sandboxRecord)
		if !ok || stored == nil {
			return nil, fmt.Errorf("invalid sandbox query record %T", item.Data())
		}
		candidate := *sandboxFromRecord(stored)
		if sandbox4ovdb.ShouldExpire(candidate, cutoff, initializationCutoff) {
			result = append(result, candidate)
			if len(result) >= limit {
				break
			}
		}
	}
	return result, nil
}

func (s *SandboxStore) update(ctx context.Context, ownerID, id string, modify func(*sandboxRecord) error) error {
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		stored, err := getSandbox(ctx, tx, id)
		if err != nil {
			return err
		}
		owner := new(sandboxOwnerRecord)
		if err = tx.Get(ctx, record.NewRecordWithData(globalKey(sandboxOwnersCollection, ownerID), owner)); err != nil {
			return err
		}
		if stored.OwnerUserID != ownerID || owner.SandboxID != id {
			return sandbox4ovdb.ErrSandboxGone
		}
		if err = modify(stored); err != nil {
			return err
		}
		return tx.Set(ctx, record.NewRecordWithData(globalKey(sandboxCollection, id), stored))
	})
}

func (s *SandboxStore) updateByID(ctx context.Context, id string, modify func(*sandboxRecord) error) error {
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		stored, err := getSandbox(ctx, tx, id)
		if err != nil {
			return err
		}
		if err = modify(stored); err != nil {
			return err
		}
		return tx.Set(ctx, record.NewRecordWithData(globalKey(sandboxCollection, id), stored))
	})
}

func getSandbox(ctx context.Context, getter dal.ReadSession, id string) (*sandboxRecord, error) {
	if id == "" {
		return nil, sandbox4ovdb.ErrSandboxGone
	}
	stored := new(sandboxRecord)
	if err := getter.Get(ctx, record.NewRecordWithData(globalKey(sandboxCollection, id), stored)); err != nil {
		return nil, err
	}
	return stored, nil
}

func putSandbox(ctx context.Context, tx dal.ReadwriteTransaction, sandbox sandbox4ovdb.Sandbox) error {
	stored := sandboxRecord{ID: sandbox.ID, OwnerUserID: sandbox.OwnerUserID, SpaceID: sandbox.SpaceID, DatasetID: sandbox.DatasetID, RequestID: sandbox.RequestID, BranchName: sandbox.BranchName, ProjectID: sandbox.ProjectID, BranchID: sandbox.BranchID, EndpointID: sandbox.EndpointID, SampleDatabaseBytes: sandbox.SampleDatabaseBytes, BranchLogicalBytes: sandbox.BranchLogicalBytes, SampleGrowthLimitBytes: sandbox.SampleGrowthLimitBytes, DatabaseSizes: sandbox.DatabaseSizes, State: string(sandbox.State), CreatedAt: sandbox.CreatedAt, LastActivityAt: sandbox.LastActivityAt, CleanupError: sandbox.CleanupError}
	return tx.Set(ctx, record.NewRecordWithData(globalKey(sandboxCollection, sandbox.ID), &stored))
}

func sandboxFromRecord(stored *sandboxRecord) *sandbox4ovdb.Sandbox {
	return &sandbox4ovdb.Sandbox{ID: stored.ID, OwnerUserID: stored.OwnerUserID, SpaceID: stored.SpaceID, DatasetID: stored.DatasetID, RequestID: stored.RequestID, BranchName: stored.BranchName, ProjectID: stored.ProjectID, BranchID: stored.BranchID, EndpointID: stored.EndpointID, SampleDatabaseBytes: stored.SampleDatabaseBytes, BranchLogicalBytes: stored.BranchLogicalBytes, SampleGrowthLimitBytes: stored.SampleGrowthLimitBytes, DatabaseSizes: stored.DatabaseSizes, State: sandbox4ovdb.State(stored.State), CreatedAt: stored.CreatedAt, LastActivityAt: stored.LastActivityAt, CleanupError: stored.CleanupError}
}
