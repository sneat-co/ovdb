package facade4ovdb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/demo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

const (
	demoWorkerURL    = "https://cloud.openvaultdb.com"
	demoOriginSuffix = "openvaultdb.com"
	demoWorkerScript = "openvaultdb-cloud"
)

// DemoService is the only demo lifecycle surface a host needs. Its
// construction and domain dependencies remain in the OVDB backend.
type DemoService interface {
	DemoSessions
	SweepExpired(context.Context) error
}

// DemoServiceConfig contains only trusted server-side values. The host reads
// environment and provides fixed Cloudflare identities; it never imports the
// lifecycle or DAL packages directly.
type DemoServiceConfig struct {
	Enabled bool

	CloudflareAccountID string
	CloudflareZoneID    string
	CloudflareAPIToken  string
	WorkerScript        string
	OriginSuffix        string
	WorkerURL           string
	ControlSecret       string
	HTTPClient          *http.Client
}

type configuredDemoService struct {
	*DemoServiceAdapter
	lifecycle *demo4ovdb.Service
}

func (s *configuredDemoService) SweepExpired(ctx context.Context) error {
	return s.lifecycle.SweepExpired(ctx)
}

var _ DemoService = (*configuredDemoService)(nil)

// NewConfiguredDemoSessions constructs the complete backend-owned lifecycle.
// It is deliberately strict: callers cannot redirect it to an arbitrary
// Worker, origin suffix, or Worker script through an environment override.
func NewConfiguredDemoSessions(ctx context.Context, c DemoServiceConfig) (DemoService, error) {
	if strings.TrimRight(strings.TrimSpace(c.WorkerURL), "/") != demoWorkerURL ||
		strings.Trim(strings.ToLower(strings.TrimSpace(c.OriginSuffix)), ".") != demoOriginSuffix ||
		strings.TrimSpace(c.WorkerScript) != demoWorkerScript {
		return nil, errors.New("OVDB demo Worker endpoint, origin suffix, and script must use fixed trusted values")
	}
	db, err := facade.GetSneatDB(ctx)
	if err != nil {
		return nil, fmt.Errorf("get OVDB demo database: %w", err)
	}
	store, err := dal4ovdb.NewDemoSessionStore(db)
	if err != nil {
		return nil, err
	}
	tunnels, err := demo4ovdb.NewCloudflareTunnelProvisioner(demo4ovdb.CloudflareTunnelConfig{
		AccountID: c.CloudflareAccountID, ZoneID: c.CloudflareZoneID, APIToken: c.CloudflareAPIToken,
		WorkerScript: demoWorkerScript, OriginSuffix: demoOriginSuffix, HTTPClient: c.HTTPClient,
	})
	if err != nil {
		return nil, err
	}
	edge, err := demo4ovdb.NewHTTPControl(demoWorkerURL, c.ControlSecret, demoOriginSuffix, c.HTTPClient)
	if err != nil {
		return nil, err
	}
	lifecycle, err := demo4ovdb.NewService(demo4ovdb.Config{
		Store: store, Spaces: registeredDemoSpaceCreator{}, Tunnels: tunnels, Edge: edge,
		IDs: demo4ovdb.NewRandomIDGenerator(), Enabled: c.Enabled,
	})
	if err != nil {
		return nil, err
	}
	adapter := NewDemoServiceAdapter(lifecycle)
	return &configuredDemoService{DemoServiceAdapter: adapter, lifecycle: lifecycle}, nil
}

// registeredDemoSpaceCreator makes the profile-linked Space and its stable
// catalogue registration one idempotent lifecycle step. A ServerGrant has no
// secret fields: it records only the fixed first-party proxy base and database.
type registeredDemoSpaceCreator struct{}

func (registeredDemoSpaceCreator) EnsureDemoSpace(ctx context.Context, ownerUserID, requestID string) (string, error) {
	if err := ensureDemoPlatformProfile(ctx, ownerUserID); err != nil {
		return "", err
	}
	spaceID, err := (demo4ovdb.SpaceFacadeCreator{}).EnsureDemoSpace(ctx, ownerUserID, requestID)
	if err != nil {
		return "", err
	}
	request := dto4spaceus.SpaceRequest{SpaceID: coretypes.SpaceID(spaceID)}
	userCtx := facade.NewContextWithUserID(ctx, ownerUserID)
	existing, err := GetServerGrant(userCtx, request)
	if err != nil {
		return "", fmt.Errorf("read OVDB demo registration: %w", err)
	}
	if existing.Grant != nil && existing.Grant.HostURL == demo4ovdb.StableProxyURL(ownerUserID) &&
		existing.Grant.DatabaseID == demo4ovdb.DatabaseID && existing.Grant.Status == dbo4ovdb.GrantStatusActive {
		return spaceID, nil
	}
	if _, err = SetServerGrant(userCtx, SetServerGrantRequest{
		SpaceRequest: request, HostURL: demo4ovdb.StableProxyURL(ownerUserID), DatabaseID: demo4ovdb.DatabaseID,
	}); err != nil {
		return "", fmt.Errorf("persist OVDB demo registration: %w", err)
	}
	return spaceID, nil
}
