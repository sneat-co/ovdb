package demo4ovdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

const (
	DatabaseID   = "demo-sneat-space"
	SpaceTitle   = "OVDB demo"
	MaxSessions  = 100
	MaxLifetime  = time.Hour
	cleanupLimit = 20 * time.Second
)

var (
	ErrDisabled    = errors.New("OVDB demo is disabled")
	ErrCapacity    = errors.New("OVDB demo capacity reached")
	ErrNotFound    = errors.New("OVDB demo session not found")
	ErrBusy        = errors.New("OVDB demo owner operation is in progress")
	ErrRateLimited = errors.New("OVDB demo owner creation is rate limited")
)

const OwnerAdmissionInterval = time.Minute

type SessionState string

const (
	SessionPending        SessionState = "pending"
	SessionActive         SessionState = "active"
	SessionCleanupPending SessionState = "cleanup_pending"
	SessionCleaned        SessionState = "cleaned"
)

// Resources are durable Cloudflare identifiers, never credentials. The
// provisioner persists each field immediately after its API call succeeds.
type Resources struct{ TunnelID, DNSID, RouteID string }

type Session struct {
	ID, OwnerUserID, SpaceID, RequestID string
	OriginTokenHash                     string
	ProxyURL                            string // Stable first-party URL; never an origin hostname.
	TunnelToken                         string // Response-only; never persisted.
	ExpiresAt                           time.Time
	LocalPort                           int
	State                               SessionState
	Resources                           Resources
	PreviousSessionID, CleanupError     string
	UncertainResources                  bool
}

type BeginResult struct {
	Session Session
	Replay  bool
}

// Store serializes every per-owner external side effect. A pending operation
// is deliberately not automatically stolen: the host-expiry sweep recovers it
// after its immutable deadline, avoiding a late publisher racing a newer run.
type Store interface {
	Begin(context.Context, Session, int) (BeginResult, error)
	PersistResources(context.Context, string, string, Resources) error
	LoadPending(context.Context, string, string) (Session, error)
	Activate(context.Context, string, string) (Session, *Session, error)
	Active(context.Context, string, string, time.Time) (*Session, error)
	BeginEnd(context.Context, string, string) (Session, error)
	BeginExpiredCleanup(context.Context, string, time.Time) (Session, error)
	CompleteCleanup(context.Context, string, string) error
	CompleteReplacementCleanup(context.Context, string, string, string) error
	MarkProvisionUncertain(context.Context, string, string, error) error
	ResolveUncertain(context.Context, string, string, Resources) error
	RecordCleanupFailure(context.Context, string, string, error) error
	Expired(context.Context, time.Time, int) ([]Session, error)
}
type SpaceCreator interface {
	EnsureDemoSpace(context.Context, string, string) (string, error)
}

// TunnelProvisioner receives a persistence callback so no Cloudflare resource
// exists only in process memory. Token regenerates connector credentials for a
// same-request replay without storing those credentials.
type TunnelProvisioner interface {
	Provision(context.Context, Session, string, func(Resources) error) (proxyURL, tunnelToken string, err error)
	Token(context.Context, Session) (string, error)
	Reconcile(context.Context, Session) (Resources, error)
	Delete(context.Context, Session) error
}
type IDGenerator interface{ NewSessionID() (string, error) }

type Service struct {
	store   Store
	spaces  SpaceCreator
	tunnels TunnelProvisioner
	edge    EdgeControl
	ids     IDGenerator
	now     func() time.Time
	enabled bool
}
type Config struct {
	Store   Store
	Spaces  SpaceCreator
	Tunnels TunnelProvisioner
	Edge    EdgeControl
	IDs     IDGenerator
	Now     func() time.Time
	Enabled bool
}

func NewService(c Config) (*Service, error) {
	if c.Store == nil || c.Spaces == nil || c.Tunnels == nil || c.Edge == nil || c.IDs == nil {
		return nil, errors.New("OVDB demo service dependencies are required")
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &Service{store: c.Store, spaces: c.Spaces, tunnels: c.Tunnels, edge: c.Edge, ids: c.IDs, now: c.Now, enabled: c.Enabled}, nil
}

// Create uses exactly the CLI-supplied local port and origin token. Only a
// one-way origin-token hash reaches the durable store.
func (s *Service) Create(ctx context.Context, owner, requestID string, localPort int, originToken string) (Session, error) {
	if !s.enabled {
		return Session{}, ErrDisabled
	}
	if !safeID(owner) || !safeID(requestID) || localPort < 1 || localPort > 65535 || originToken == "" {
		return Session{}, errors.New("invalid demo session request")
	}
	spaceID, err := s.spaces.EnsureDemoSpace(ctx, owner, "ovdb-demo-sneat-space")
	if err != nil {
		return Session{}, fmt.Errorf("ensure demo Space: %w", err)
	}
	id, err := s.ids.NewSessionID()
	if err != nil {
		return Session{}, err
	}
	if !safeSessionID(id) {
		return Session{}, errors.New("generated invalid demo session ID")
	}
	now := s.now().UTC()
	// A Cloudflare create may have succeeded even if its response is lost. Mark
	// the durable reservation uncertain before the first outbound request so a
	// process death can only be recovered by exact-name reconciliation, never by
	// freeing capacity from an empty in-process resource list.
	candidate := Session{ID: id, OwnerUserID: owner, SpaceID: spaceID, RequestID: requestID, LocalPort: localPort, OriginTokenHash: tokenHash(originToken), ProxyURL: StableProxyURL(owner), ExpiresAt: now.Add(MaxLifetime), State: SessionPending, UncertainResources: true}
	begin, err := s.store.Begin(ctx, candidate, MaxSessions)
	if err != nil {
		return Session{}, err
	}
	if begin.Replay {
		begin.Session.TunnelToken, err = s.tunnels.Token(ctx, begin.Session)
		if err != nil {
			return Session{}, fmt.Errorf("regenerate demo tunnel token: %w", err)
		}
		return begin.Session, nil
	}
	candidate = begin.Session
	originURL, tunnelToken, err := s.tunnels.Provision(ctx, candidate, originToken, func(resources Resources) error { return s.store.PersistResources(ctx, owner, candidate.ID, resources) })
	if err != nil {
		_ = s.store.MarkProvisionUncertain(ctx, owner, candidate.ID, err)
		s.abandon(ctx, candidate, err)
		return Session{}, fmt.Errorf("provision demo tunnel (capacity retained until reconciliation): %w", err)
	}
	latest, err := s.store.LoadPending(ctx, owner, candidate.ID)
	if err != nil {
		return Session{}, fmt.Errorf("reload provisioned demo resources: %w", err)
	}
	if err = s.store.ResolveUncertain(ctx, owner, candidate.ID, latest.Resources); err != nil {
		s.abandon(ctx, candidate, err)
		return Session{}, fmt.Errorf("confirm durable demo resources: %w", err)
	}
	if err = s.edge.Put(ctx, candidate.ID, EdgeSession{OwnerUserID: owner, SpaceID: spaceID, DatabaseID: DatabaseID, ExpiresAt: candidate.ExpiresAt, OriginURL: originURL, OriginToken: originToken}); err != nil {
		s.abandon(ctx, candidate, err)
		return Session{}, fmt.Errorf("publish demo edge session: %w", err)
	}
	active, previous, err := s.store.Activate(ctx, owner, candidate.ID)
	if err != nil {
		s.abandon(ctx, candidate, err)
		return Session{}, fmt.Errorf("activate demo session: %w", err)
	}
	if previous != nil {
		// New access stays usable if old cleanup fails. The failure is durable,
		// keeps capacity occupied, and blocks a different owner operation.
		s.cleanupReplacement(ctx, active.ID, *previous)
	}
	active.TunnelToken = tunnelToken
	return active, nil
}

func (s *Service) Get(ctx context.Context, owner, spaceID string) (Session, error) {
	session, err := s.store.Active(ctx, owner, spaceID, s.now().UTC())
	if err != nil {
		return Session{}, err
	}
	return *session, nil
}
func (s *Service) End(ctx context.Context, owner, id string) error {
	session, err := s.store.BeginEnd(ctx, owner, id)
	if err != nil {
		return err
	}
	return s.cleanup(ctx, session, true)
}

// SweepExpired is host-scheduled, never a Cloud Run background loop. Pending
// work is recovered only after fixed expiry; that bounded liveness loss avoids
// a crash's late publisher racing a newer run.
func (s *Service) SweepExpired(ctx context.Context) error {
	items, err := s.store.Expired(ctx, s.now().UTC(), MaxSessions)
	if err != nil {
		return err
	}
	var failures []error
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return errors.Join(errors.Join(failures...), err)
		}
		if item.UncertainResources {
			resources, reconcileErr := s.tunnels.Reconcile(ctx, item)
			if reconcileErr != nil {
				failures = append(failures, fmt.Errorf("reconcile uncertain demo resources: %w", reconcileErr))
				continue
			}
			if reconcileErr = s.store.ResolveUncertain(ctx, item.OwnerUserID, item.ID, resources); reconcileErr != nil {
				failures = append(failures, fmt.Errorf("persist reconciled demo resources: %w", reconcileErr))
				continue
			}
			item.Resources, item.UncertainResources = resources, false
		}
		session, beginErr := s.store.BeginExpiredCleanup(ctx, item.ID, s.now().UTC())
		if beginErr != nil {
			if !errors.Is(beginErr, ErrBusy) && !errors.Is(beginErr, ErrNotFound) {
				failures = append(failures, beginErr)
			}
			continue
		}
		if cleanupErr := s.cleanup(ctx, session, true); cleanupErr != nil {
			failures = append(failures, cleanupErr)
		}
	}
	return errors.Join(failures...)
}
func (s *Service) abandon(ctx context.Context, session Session, cause error) {
	latest, err := s.store.LoadPending(ctx, session.OwnerUserID, session.ID)
	if err != nil {
		return // Leave the durable reservation fail-closed for expiry recovery.
	}
	if err = s.cleanup(ctx, latest, true); err != nil {
		_ = s.store.RecordCleanupFailure(ctx, latest.OwnerUserID, latest.ID, errors.Join(cause, err))
	}
}
func (s *Service) cleanup(ctx context.Context, session Session, complete bool) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
	defer cancel()
	edgeErr := s.edge.Delete(cleanupCtx, session.ID)
	tunnelErr := s.tunnels.Delete(cleanupCtx, session)
	if edgeErr != nil || tunnelErr != nil {
		failure := errors.Join(
			wrapCleanupError("delete demo edge session", edgeErr),
			wrapCleanupError("delete demo tunnel", tunnelErr),
		)
		_ = s.store.RecordCleanupFailure(cleanupCtx, session.OwnerUserID, session.ID, failure)
		return failure
	}
	if complete {
		if err := s.store.CompleteCleanup(cleanupCtx, session.OwnerUserID, session.ID); err != nil {
			return fmt.Errorf("complete demo cleanup: %w", err)
		}
	}
	return nil
}
func (s *Service) cleanupReplacement(ctx context.Context, operationID string, previous Session) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
	defer cancel()
	edgeErr := s.edge.Delete(cleanupCtx, previous.ID)
	tunnelErr := s.tunnels.Delete(cleanupCtx, previous)
	if edgeErr != nil || tunnelErr != nil {
		_ = s.store.RecordCleanupFailure(cleanupCtx, previous.OwnerUserID, operationID, errors.Join(
			wrapCleanupError("delete demo edge session", edgeErr),
			wrapCleanupError("delete demo tunnel", tunnelErr),
		))
		return
	}
	if err := s.store.CompleteReplacementCleanup(cleanupCtx, previous.OwnerUserID, operationID, previous.ID); err != nil {
		_ = s.store.RecordCleanupFailure(cleanupCtx, previous.OwnerUserID, operationID, err)
	}
}

func wrapCleanupError(action string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", action, err)
}
func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// StableProxyURL is public control-plane metadata. The per-session Cloudflare
// hostname is internal transport state and must never be returned to clients.
func StableProxyURL(ownerUserID string) string {
	return "https://cloud.openvaultdb.com/users/" + ownerUserID + "/demo-sneat-space/ovdb"
}
