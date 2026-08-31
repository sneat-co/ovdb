// Copyright 2026 Sneat
package facade4ovdb

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/deviceauth4ovdb"
	"github.com/sneat-co/sneat-go-core/facade"
)

const defaultDeviceAuthPublicOrigin = "https://cloud.openvaultdb.com"

// NewDeviceAuthService builds the backend-owned device authorization service
// from the host DALgo database and runtime secret configuration.
func NewDeviceAuthService(ctx context.Context) (*deviceauth4ovdb.Service, error) {
	db, err := facade.GetSneatDB(ctx)
	if err != nil {
		return nil, fmt.Errorf("get device authorization database: %w", err)
	}
	store, err := dal4ovdb.NewDeviceAuthStore(db)
	if err != nil {
		return nil, err
	}
	pepper, err := deviceauth4ovdb.DecodePepper(os.Getenv(const4ovdb.EnvDeviceAuthPepper))
	if err != nil {
		return nil, fmt.Errorf("configure %s: %w", const4ovdb.EnvDeviceAuthPepper, err)
	}
	publicOrigin := strings.TrimSpace(os.Getenv(const4ovdb.EnvDeviceAuthPublicOrigin))
	if publicOrigin == "" {
		publicOrigin = defaultDeviceAuthPublicOrigin
	}
	return deviceauth4ovdb.NewService(store, deviceauth4ovdb.Config{
		Pepper: pepper, PublicOrigin: publicOrigin,
	})
}
