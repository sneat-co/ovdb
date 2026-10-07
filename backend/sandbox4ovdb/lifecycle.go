package sandbox4ovdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"time"
)

var (
	ErrSandboxExists = errors.New("a writable demo sandbox already exists for this user")
	ErrSandboxBusy   = errors.New("demo sandbox lifecycle operation is already in progress")
	ErrSandboxGone   = errors.New("demo sandbox is unavailable")
)

type State string

const (
	StatePending                    State = "pending"
	StateActive                     State = "active"
	StateDeleting                   State = "deleting"
	StateUncertain                  State = "uncertain"
	SandboxInitializationCleanupTTL       = 15 * time.Minute
	UnknownBranchAbsenceGrace             = DefaultProvisionTimeout + SandboxInitializationCleanupTTL
)

type Sandbox struct {
	ID, OwnerUserID, SpaceID, DatasetID, RequestID                  string
	BranchName, ProjectID, BranchID, EndpointID                     string
	SampleDatabaseBytes, BranchLogicalBytes, SampleGrowthLimitBytes int64
	DatabaseSizes                                                   map[string]int64
	State                                                           State
	CreatedAt, LastActivityAt                                       time.Time
	CleanupError                                                    string
}

type Store interface {
	Reserve(context.Context, Sandbox, int) (Sandbox, bool, error)
	PersistBranchResources(context.Context, string, string, string, string, string, int64) error
	MarkUncertain(context.Context, string, string, string) error
	ActivateBranch(context.Context, string, string, map[string]int64, int64, int64) error
	LoadOwner(context.Context, string) (Sandbox, error)
	Touch(context.Context, string, time.Time) error
	BeginQuery(context.Context, string, string, string, time.Time, time.Duration) error
	EndQuery(context.Context, string, string, string) error
	BeginDelete(context.Context, string, string) (Sandbox, error)
	CompleteDelete(context.Context, string, string) error
	RecordCleanupFailure(context.Context, string, string, error) error
	Expired(context.Context, time.Time, time.Time, int) ([]Sandbox, error)
}

type IDGenerator interface{ NewID() (string, error) }
type randomIDGenerator struct{}

func (randomIDGenerator) NewID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

var safeOwnerID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var safeRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,96}$`)
