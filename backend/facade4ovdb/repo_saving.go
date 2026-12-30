package facade4ovdb

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/autosave4ovdb"
	"github.com/sneat-co/ovdb/backend/connect4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

// ErrRepoSavingNotConfigured is returned when the host has not wired automatic
// repository saving via ConfigureRepoSaving.
var ErrRepoSavingNotConfigured = errors.New("automatic repository saving is not configured on this server")

// RepoSaving bundles the wired automatic repository saving components for the host:
// the Firestore commit Observer, the background Saver, a task runner function, and
// the connect4ovdb Service used by HTTP routes.
type RepoSaving struct {
	Observer *autosave4ovdb.Observer
	Saver    *autosave4ovdb.Saver
	RunTask  func(ctx context.Context, task autosave4ovdb.Task) error
	Service  *connect4ovdb.Service
}

type configuredSpaceMembership struct{}

func (configuredSpaceMembership) IsSpaceAdmin(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error) {
	return isSpaceAdmin(ctx, tx, spaceID, userID)
}

func (configuredSpaceMembership) IsSpaceMember(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, userID string) (bool, error) {
	return isSpaceMember(ctx, tx, spaceID, userID)
}

// NewRepoSaving builds all components needed by the host for automatic Space
// saving to private GitHub repositories.
func NewRepoSaving(
	getDB autosave4ovdb.DBGetter,
	minter *token4ovdb.Minter,
	verifier *token4ovdb.InstallationVerifier,
	httpClient *http.Client,
	queue autosave4ovdb.Queue,
) (*RepoSaving, error) {
	if minter == nil {
		return nil, errors.New("GitHub token minter is required")
	}
	if verifier == nil {
		return nil, errors.New("GitHub installation verifier is required")
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	observer, obsErr := autosave4ovdb.NewObserver(autosave4ovdb.ObserverConfig{
		Queue: queue,
	})
	saver, saverErr := autosave4ovdb.NewSaver(autosave4ovdb.SaverConfig{
		GetDB:            getDB,
		Queue:            queue,
		CommitterFactory: autosave4ovdb.NewGitHubCommitterFactory(minter, httpClient),
	})
	store, storeErr := connect4ovdb.NewDALStore(getDB, configuredSpaceMembership{})
	service, svcErr := connect4ovdb.NewService(connect4ovdb.Config{
		Store:         store,
		GitHub:        verifier,
		Saver:         saver,
		Queue:         queue,
		OAuthClientID: verifier.ClientID(),
		InstallURL:    strings.TrimSpace(os.Getenv(const4ovdb.EnvGitHubAppInstallURL)),
	})
	if err := errors.Join(obsErr, saverErr, storeErr, svcErr); err != nil {
		return nil, err
	}
	return &RepoSaving{
		Observer: observer,
		Saver:    saver,
		RunTask: func(ctx context.Context, task autosave4ovdb.Task) error {
			if task.Session != "" {
				return service.CleanupSession(ctx, task.Session)
			}
			return saver.Run(ctx, task)
		},
		Service: service,
	}, nil
}

var (
	repoSavingMu      sync.RWMutex
	repoSavingService *connect4ovdb.Service
)

// ConfigureRepoSaving binds the host's RepoSaving bundle so api4ovdb routes
// can serve the private-repository saving endpoints. Passing nil disables them.
func ConfigureRepoSaving(rs *RepoSaving) {
	repoSavingMu.Lock()
	defer repoSavingMu.Unlock()
	if rs == nil {
		repoSavingService = nil
		return
	}
	repoSavingService = rs.Service
}

// RepoSavingService returns the configured connect4ovdb Service for HTTP routes.
func RepoSavingService() (*connect4ovdb.Service, error) {
	repoSavingMu.RLock()
	svc := repoSavingService
	repoSavingMu.RUnlock()
	if svc == nil {
		return nil, ErrRepoSavingNotConfigured
	}
	return svc, nil
}
