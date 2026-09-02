package facade4ovdb

import (
	"context"

	"github.com/sneat-co/ovdb/backend/demo4ovdb"
)

// DemoServiceAdapter is the facade boundary between the backend lifecycle and
// the host-facing DTOs. Keeping it here avoids a Go import cycle: facade4ovdb
// already owns DALgo composition while demo4ovdb owns the business lifecycle.
type DemoServiceAdapter struct{ Service *demo4ovdb.Service }

func NewDemoServiceAdapter(service *demo4ovdb.Service) *DemoServiceAdapter {
	return &DemoServiceAdapter{Service: service}
}

var _ DemoSessions = (*DemoServiceAdapter)(nil)

func (a *DemoServiceAdapter) Create(ctx context.Context, owner string, request DemoSessionRequest) (DemoSession, error) {
	session, err := a.Service.Create(ctx, owner, request.RequestID, request.LocalPort, request.OriginToken)
	if err != nil {
		return DemoSession{}, err
	}
	return demoSessionFromLifecycle(session), nil
}
func (a *DemoServiceAdapter) Get(ctx context.Context, owner, spaceID string) (DemoSessionMetadata, error) {
	session, err := a.Service.Get(ctx, owner, spaceID)
	if err != nil {
		return DemoSessionMetadata{}, err
	}
	return DemoSessionMetadata{SessionID: session.ID, OwnerUserID: session.OwnerUserID, SpaceID: session.SpaceID, SpaceType: "group", DatabaseID: demo4ovdb.DatabaseID, ExpiresAt: session.ExpiresAt, ProxyURL: stableDemoDatabaseURL(session.OwnerUserID), AppURL: "https://listus.app/space/group/" + session.SpaceID + "/lists"}, nil
}
func (a *DemoServiceAdapter) End(ctx context.Context, owner, sessionID string) error {
	return a.Service.End(ctx, owner, sessionID)
}
func demoSessionFromLifecycle(session demo4ovdb.Session) DemoSession {
	return DemoSession{SessionID: session.ID, OwnerUserID: session.OwnerUserID, SpaceID: session.SpaceID, SpaceType: "group", DatabaseID: demo4ovdb.DatabaseID, ExpiresAt: session.ExpiresAt, ProxyURL: stableDemoDatabaseURL(session.OwnerUserID), AppURL: "https://listus.app/space/group/" + session.SpaceID + "/lists", TunnelToken: session.TunnelToken}
}

func stableDemoDatabaseURL(ownerUserID string) string {
	return demo4ovdb.StableProxyURL(ownerUserID)
}
