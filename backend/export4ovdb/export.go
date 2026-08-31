// Package export4ovdb defines the one-time, data-bearing Space export boundary.
// Snapshot bytes are request-scoped and are never fields on durable records.
package export4ovdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"gopkg.in/yaml.v3"
)

const SneatAppSpaceExportProfile = "sneat.app-space-export.v1"

var (
	ErrExportNotFound            = errors.New("space export not found")
	ErrRepeatedExport            = errors.New("a merged Space export already exists")
	ErrExportConflict            = errors.New("space export conflicts with repository state")
	ErrExportDisconnected        = errors.New("space export repository connection is disconnected")
	ErrSnapshotReaderUnavailable = errors.New("complete Space snapshot reader is not configured")
)

type State string

const (
	StateCreating       State = "creating"
	StateDisconnected   State = "disconnected"
	StateReadyToMerge   State = "ready_to_merge"
	StateChecksFailed   State = "checks_failed"
	StateClosedUnmerged State = "closed_unmerged"
	StateMerged         State = "merged"
	StateFailed         State = "failed"
)

type File struct {
	Path    string
	Content []byte
}
type Snapshot struct {
	SpaceID        string
	SourceRevision string
	SchemaIdentity string
	CreatedAt      time.Time
	Files          []File
}
type SnapshotReader interface {
	ReadCompleteSpaceSnapshot(context.Context, string) (Snapshot, error)
}

type Request struct {
	ApplicationID  string
	ConnectionID   string
	SpaceID        string
	IdempotencyKey string
}
type Receipt struct {
	ID              string                          `json:"id" firestore:"id"`
	ApplicationID   string                          `json:"applicationId" firestore:"applicationId"`
	ConnectionID    string                          `json:"connectionId" firestore:"connectionId"`
	SpaceID         string                          `json:"spaceId" firestore:"spaceId"`
	IdempotencyKey  string                          `json:"idempotencyKey" firestore:"idempotencyKey"`
	SourceRevision  string                          `json:"sourceRevision" firestore:"sourceRevision"`
	SchemaIdentity  string                          `json:"schemaIdentity" firestore:"schemaIdentity"`
	RepositoryID    int64                           `json:"repositoryId" firestore:"repositoryId"`
	InstallationID  int64                           `json:"installationId" firestore:"installationId"`
	Owner           string                          `json:"owner" firestore:"owner"`
	Repository      string                          `json:"repository" firestore:"repository"`
	Branch          string                          `json:"branch" firestore:"branch"`
	BaseHeadSHA     string                          `json:"baseHeadSha" firestore:"baseHeadSha"`
	ExportBranch    string                          `json:"exportBranch" firestore:"exportBranch"`
	ExportHeadSHA   string                          `json:"exportHeadSha" firestore:"exportHeadSha"`
	PRNumber        int                             `json:"prNumber,omitempty" firestore:"prNumber,omitempty"`
	PRURL           string                          `json:"prUrl,omitempty" firestore:"prUrl,omitempty"`
	CheckedHeadSHA  string                          `json:"checkedHeadSha,omitempty" firestore:"checkedHeadSha,omitempty"`
	ManagedPath     string                          `json:"managedPath" firestore:"managedPath"`
	CheckConclusion connection4ovdb.CheckConclusion `json:"checkConclusion,omitempty" firestore:"checkConclusion,omitempty"`
	MergeCommitSHA  string                          `json:"mergeCommitSha,omitempty" firestore:"mergeCommitSha,omitempty"`
	State           State                           `json:"state" firestore:"state"`
	CreatedAt       time.Time                       `json:"createdAt" firestore:"createdAt"`
	UpdatedAt       time.Time                       `json:"updatedAt" firestore:"updatedAt"`
	CompletedAt     time.Time                       `json:"completedAt,omitempty" firestore:"completedAt,omitempty"`
}

func (r Request) Validate() error {
	if strings.TrimSpace(r.ApplicationID) == "" || strings.TrimSpace(r.ConnectionID) == "" || strings.TrimSpace(r.SpaceID) == "" || strings.TrimSpace(r.IdempotencyKey) == "" {
		return errors.New("application, connection, Space, and idempotency identities are required")
	}
	if strings.ContainsAny(r.SpaceID, "/\\") || strings.Contains(r.SpaceID, "..") {
		return errors.New("space ID is not path-safe")
	}
	return nil
}
func (s Snapshot) Validate() error {
	if err := validateSpaceID(s.SpaceID); err != nil {
		return err
	}
	if s.SchemaIdentity != SneatAppSpaceExportProfile {
		return fmt.Errorf("snapshot schema identity must be %q", SneatAppSpaceExportProfile)
	}
	if s.CreatedAt.IsZero() {
		return errors.New("snapshot creation time is required")
	}
	if len(s.Files) != 1 {
		return errors.New("snapshot must contain exactly one managed data file")
	}
	file := s.Files[0]
	if file.Path != managedSpaceFilePath(s.SpaceID) {
		return fmt.Errorf("snapshot path must be %q", managedSpaceFilePath(s.SpaceID))
	}
	if len(file.Content) == 0 {
		return errors.New("snapshot content is required")
	}
	var envelope struct {
		SnapshotFormat string    `yaml:"snapshotFormat"`
		SpaceID        string    `yaml:"spaceId"`
		Document       yaml.Node `yaml:"document"`
	}
	if err := yaml.Unmarshal(file.Content, &envelope); err != nil {
		return fmt.Errorf("decode snapshot envelope: %w", err)
	}
	if envelope.SnapshotFormat != SneatAppFirestoreSpaceSnapshotFormat {
		return fmt.Errorf("snapshot format must be %q", SneatAppFirestoreSpaceSnapshotFormat)
	}
	if envelope.SpaceID != s.SpaceID {
		return errors.New("snapshot envelope Space ID does not match snapshot identity")
	}
	if envelope.Document.Kind != yaml.MappingNode {
		return errors.New("snapshot document envelope is required")
	}
	return nil
}

func validateSpaceID(spaceID string) error {
	if strings.TrimSpace(spaceID) == "" || strings.ContainsAny(spaceID, "/\\") || strings.Contains(spaceID, "..") {
		return errors.New("space ID is not path-safe")
	}
	return nil
}

func managedSpaceFilePath(spaceID string) string {
	return "sneat/spaces/" + spaceID + "/space.yaml"
}
func DeterministicSourceRevision(s Snapshot) string {
	files := append([]File(nil), s.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	h := sha256.New()
	h.Write([]byte(s.SchemaIdentity))
	for _, f := range files {
		h.Write([]byte("\x00" + f.Path + "\x00"))
		h.Write(f.Content)
	}
	return hex.EncodeToString(h.Sum(nil))
}

type Store interface {
	GetExport(context.Context, string) (*Receipt, error)
	GetByIdempotency(context.Context, string, string, string, string) (*Receipt, error)
	CreateExport(context.Context, *Receipt) error
	UpdateExport(context.Context, string, func(*Receipt) error) (*Receipt, error)
}
type ConnectionReader interface {
	GetConnection(context.Context, string) (*connection4ovdb.Connection, error)
}
type Provider interface {
	CreateExport(context.Context, *connection4ovdb.Connection, Snapshot, string) (Receipt, error)
	RefreshExport(context.Context, *Receipt) (Receipt, error)
}

type Service struct {
	Connections ConnectionReader
	Store       Store
	Reader      SnapshotReader
	Provider    Provider
	Now         func() time.Time
}

func (s *Service) Start(ctx context.Context, r Request) (*Receipt, error) {
	if s.Connections == nil || s.Store == nil || s.Provider == nil {
		return nil, ErrSnapshotReaderUnavailable
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if s.Reader == nil {
		return nil, ErrSnapshotReaderUnavailable
	}
	c, err := s.Connections.GetConnection(ctx, r.ConnectionID)
	if err != nil {
		return nil, err
	}
	if c.ApplicationID != r.ApplicationID || !contains(c.SpaceIDs, r.SpaceID) || c.Onboarding.State != connection4ovdb.OnboardingReady {
		return nil, fmt.Errorf("connection is not ready for this Space")
	}
	reused := false
	if old, err := s.Store.GetByIdempotency(ctx, r.ApplicationID, r.ConnectionID, r.SpaceID, r.IdempotencyKey); err == nil {
		if old.State == StateMerged {
			return nil, ErrRepeatedExport
		}
		if old.IdempotencyKey == r.IdempotencyKey {
			return old, nil
		}
		if old.State != StateFailed && old.State != StateClosedUnmerged {
			return nil, ErrExportConflict
		}
		reused = true
		if _, err = s.Store.UpdateExport(ctx, old.ID, func(dst *Receipt) error {
			dst.IdempotencyKey = r.IdempotencyKey
			dst.State = StateCreating
			dst.UpdatedAt = nowUTC(s.Now)
			return nil
		}); err != nil {
			return nil, err
		}
		old.IdempotencyKey = r.IdempotencyKey
	} else if !errors.Is(err, ErrExportNotFound) {
		return nil, err
	}
	snap, err := s.Reader.ReadCompleteSpaceSnapshot(ctx, r.SpaceID)
	if err != nil {
		return nil, err
	}
	if snap.SpaceID != r.SpaceID {
		return nil, errors.New("snapshot Space ID does not match export request")
	}
	if err = snap.Validate(); err != nil {
		return nil, err
	}
	snap.SourceRevision = DeterministicSourceRevision(snap)
	now := nowUTC(s.Now)
	reserved := Receipt{ID: exportID(r), ApplicationID: r.ApplicationID, ConnectionID: r.ConnectionID, SpaceID: r.SpaceID, IdempotencyKey: r.IdempotencyKey, SourceRevision: snap.SourceRevision, SchemaIdentity: snap.SchemaIdentity, State: StateCreating, CreatedAt: now, UpdatedAt: now}
	if !reused {
		err = s.Store.CreateExport(ctx, &reserved)
	}
	if err != nil {
		if existing, getErr := s.Store.GetExport(ctx, reserved.ID); getErr == nil && existing.IdempotencyKey == r.IdempotencyKey {
			return existing, nil
		}
		return nil, err
	}
	receipt, err := s.Provider.CreateExport(ctx, c, snap, r.IdempotencyKey)
	if err != nil {
		state := StateFailed
		if errors.Is(err, ErrExportDisconnected) {
			state = StateDisconnected
		}
		_, _ = s.Store.UpdateExport(ctx, reserved.ID, func(dst *Receipt) error { dst.State = state; return nil })
		return nil, err
	}
	receipt.ID = reserved.ID
	receipt.ApplicationID = r.ApplicationID
	receipt.ConnectionID = r.ConnectionID
	receipt.SpaceID = r.SpaceID
	receipt.IdempotencyKey = r.IdempotencyKey
	receipt.SourceRevision = snap.SourceRevision
	receipt.SchemaIdentity = snap.SchemaIdentity
	receipt.ManagedPath = "sneat/spaces/" + r.SpaceID + "/"
	receipt.CreatedAt = now
	receipt.UpdatedAt = now
	if _, err = s.Store.UpdateExport(ctx, reserved.ID, func(dst *Receipt) error { *dst = receipt; return nil }); err != nil {
		return nil, err
	}
	return &receipt, nil
}
func (s *Service) Refresh(ctx context.Context, r Request, exportID string) (*Receipt, error) {
	if s.Store == nil || s.Provider == nil {
		return nil, ErrSnapshotReaderUnavailable
	}
	if strings.TrimSpace(r.ApplicationID) == "" || strings.TrimSpace(r.ConnectionID) == "" || strings.TrimSpace(r.SpaceID) == "" {
		return nil, errors.New("application, connection, and Space identities are required")
	}
	if strings.ContainsAny(r.SpaceID, "/\\") || strings.Contains(r.SpaceID, "..") {
		return nil, errors.New("space ID is not path-safe")
	}
	var old *Receipt
	var err error
	if strings.TrimSpace(exportID) != "" {
		old, err = s.Store.GetExport(ctx, exportID)
	} else {
		old, err = s.Store.GetByIdempotency(ctx, r.ApplicationID, r.ConnectionID, r.SpaceID, r.IdempotencyKey)
	}
	if err != nil {
		return nil, err
	}
	if old.ApplicationID != r.ApplicationID || old.SpaceID != r.SpaceID {
		return nil, errors.New("export identity mismatch")
	}
	updated, err := s.Provider.RefreshExport(ctx, old)
	if err != nil {
		if errors.Is(err, ErrExportDisconnected) || errors.Is(err, ErrExportConflict) {
			state := StateFailed
			if errors.Is(err, ErrExportDisconnected) {
				state = StateDisconnected
			}
			_, _ = s.Store.UpdateExport(ctx, old.ID, func(dst *Receipt) error { dst.State = state; return nil })
		}
		return nil, err
	}
	return s.Store.UpdateExport(ctx, old.ID, func(dst *Receipt) error { *dst = updated; dst.ID = old.ID; dst.UpdatedAt = time.Now(); return nil })
}
func exportID(r Request) string {
	return r.ApplicationID + ":" + r.ConnectionID + ":" + r.SpaceID
}
func nowUTC(now func() time.Time) time.Time {
	if now != nil {
		return now().UTC()
	}
	return time.Now().UTC()
}
func contains(v []string, s string) bool {
	for _, x := range v {
		if x == s {
			return true
		}
	}
	return false
}
