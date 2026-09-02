package demo4ovdb

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	DatabaseID  = "demo-sneat-space"
	SpaceTitle  = "OVDB demo"
	MaxSessions = 100
	MaxLifetime = time.Hour
)

var (
	ErrDisabled = errors.New("OVDB demo is disabled")
	ErrCapacity = errors.New("OVDB demo capacity reached")
	ErrNotFound = errors.New("OVDB demo session not found")
)

type Session struct {
	ID, OwnerUserID, SpaceID, RequestID, OriginURL, OriginToken, TunnelToken string
	ExpiresAt                                                                time.Time
	EndedAt                                                                  *time.Time
}
type Store interface {
	Reserve(context.Context, Session, int) (*Session, error)
	Active(context.Context, string, string) (*Session, error)
	End(context.Context, string, string, time.Time) (*Session, error)
}
type SpaceCreator interface {
	EnsureDemoSpace(context.Context, string, string) (string, error)
}
type TunnelProvisioner interface {
	Provision(context.Context, string) (originURL, originToken, tunnelToken string, err error)
	Delete(context.Context, string) error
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
func (s *Service) Create(ctx context.Context, owner, requestID string) (Session, error) {
	if !s.enabled {
		return Session{}, ErrDisabled
	}
	if !safeID(owner) || !safeID(requestID) {
		return Session{}, errors.New("invalid demo owner or request ID")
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
	session := Session{ID: id, OwnerUserID: owner, SpaceID: spaceID, RequestID: requestID, ExpiresAt: now.Add(MaxLifetime)}
	replaced, err := s.store.Reserve(ctx, session, MaxSessions)
	if err != nil {
		return Session{}, err
	}
	if replaced != nil {
		s.cleanup(ctx, *replaced)
	}
	origin, originToken, tunnelToken, err := s.tunnels.Provision(ctx, id)
	if err != nil {
		_, _ = s.store.End(ctx, owner, id, now)
		return Session{}, fmt.Errorf("provision demo tunnel: %w", err)
	}
	session.OriginURL, session.OriginToken, session.TunnelToken = origin, originToken, tunnelToken
	if err = s.edge.Put(ctx, id, EdgeSession{OwnerUserID: owner, SpaceID: spaceID, DatabaseID: DatabaseID, ExpiresAt: session.ExpiresAt, OriginURL: origin, OriginToken: originToken}); err != nil {
		_ = s.tunnels.Delete(ctx, id)
		_, _ = s.store.End(ctx, owner, id, now)
		return Session{}, fmt.Errorf("publish demo edge session: %w", err)
	}
	return session, nil
}
func (s *Service) End(ctx context.Context, owner, id string) error {
	session, err := s.store.End(ctx, owner, id, s.now().UTC())
	if err != nil {
		return err
	}
	s.cleanup(ctx, *session)
	return nil
}
func (s *Service) cleanup(ctx context.Context, session Session) {
	_ = s.edge.Delete(ctx, session.ID)
	_ = s.tunnels.Delete(ctx, session.ID)
}
