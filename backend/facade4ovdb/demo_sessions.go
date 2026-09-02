package facade4ovdb

import (
	"context"
	"errors"
	"time"
)

// DemoSessionRequest is the private-backend equivalent of the public demo
// client request. OriginToken is transport-only and must not be persisted in
// Firestore; the edge encrypts it before writing transient KV state.
type DemoSessionRequest struct {
	RequestID   string `json:"requestId"`
	App         string `json:"app"`
	LocalPort   int    `json:"localPort"`
	OriginToken string `json:"originToken"`
}

type DemoSession struct {
	SessionID   string    `json:"sessionId"`
	OwnerUserID string    `json:"ownerUserId"`
	SpaceID     string    `json:"spaceId"`
	SpaceType   string    `json:"spaceType"`
	DatabaseID  string    `json:"databaseId"`
	ExpiresAt   time.Time `json:"expiresAt"`
	ProxyURL    string    `json:"proxyUrl"`
	AppURL      string    `json:"appUrl"`
	TunnelToken string    `json:"tunnelToken,omitempty"`
}

type DemoSessionMetadata struct {
	SessionID   string    `json:"sessionId"`
	OwnerUserID string    `json:"ownerUserId"`
	SpaceID     string    `json:"spaceId"`
	SpaceType   string    `json:"spaceType"`
	DatabaseID  string    `json:"databaseId"`
	ExpiresAt   time.Time `json:"expiresAt"`
	ProxyURL    string    `json:"proxyUrl"`
	AppURL      string    `json:"appUrl"`
}

// DemoSessions is the host-bound control-plane port. The sneat-go composition
// supplies the transactional Space facade and Cloudflare provisioning adapter.
// A nil binding deliberately keeps deployment disabled.
type DemoSessions interface {
	Create(context.Context, string, DemoSessionRequest) (DemoSession, error)
	Get(context.Context, string, string) (DemoSessionMetadata, error)
	End(context.Context, string, string) error
}

var demoSessions DemoSessions

func ConfigureDemoSessions(controller DemoSessions) { demoSessions = controller }

func NewDemoSessions(context.Context) (DemoSessions, error) {
	if demoSessions == nil {
		return nil, errors.New("OVDB demo sessions are not configured")
	}
	return demoSessions, nil
}
