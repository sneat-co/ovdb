package facade4ovdb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/onboarding4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/strongo/logus"
)

const SneatAppApplicationID = "sneat.app"

type StartGitHubConnectionResponse struct {
	AuthorizationURL string    `json:"authorizationUrl"`
	State            string    `json:"state"`
	ExpiresAt        time.Time `json:"expiresAt"`
}

type CompleteGitHubConnectionRequest struct {
	State string `json:"state"`
	Code  string `json:"code"`
}

func (r CompleteGitHubConnectionRequest) Validate() error {
	if strings.TrimSpace(r.State) == "" || strings.TrimSpace(r.Code) == "" {
		return errors.New("state and GitHub authorization code are required")
	}
	return nil
}

type GitHubConnectionResponse struct {
	Connection *connection4ovdb.Connection `json:"connection"`
}

type RefreshGitHubConnectionRequest struct {
	dto4spaceus.SpaceRequest
	ConnectionID string `json:"connectionID"`
}

func (r RefreshGitHubConnectionRequest) Validate() error {
	if err := r.SpaceRequest.Validate(); err != nil {
		return err
	}
	return nil
}

type githubConnectionService interface {
	Start(ctx context.Context, request onboarding4ovdb.StartRequest) (onboarding4ovdb.StartResult, error)
	Complete(ctx context.Context, request onboarding4ovdb.CompleteRequest) (*connection4ovdb.Connection, error)
	Refresh(ctx context.Context, request onboarding4ovdb.RefreshRequest) (*connection4ovdb.Connection, error)
}

// openStore opens a store of the control-plane database.
func openStore[S any](ctx context.Context, open func(dal.DB) (S, error)) (store S, err error) {
	db, err := facade.GetSneatDB(ctx)
	if err != nil {
		return store, fmt.Errorf("get control-plane database: %w", err)
	}
	return open(db)
}

var newGitHubConnectionService = func(ctx context.Context) (githubConnectionService, error) {
	return defaultGitHubConnectionService(ctx)
}

var lookupGitHubConnectionForSpace = func(ctx context.Context, applicationID, spaceID string) (*connection4ovdb.Connection, error) {
	store, err := openStore(ctx, dal4ovdb.NewConnectionStore)
	if err != nil {
		return nil, err
	}
	return store.GetConnectionForSpace(ctx, applicationID, spaceID)
}

func StartGitHubConnection(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (StartGitHubConnectionResponse, error) {
	if err := request.Validate(); err != nil {
		return StartGitHubConnectionResponse{}, err
	}
	userID := ctx.User().GetUserID()
	if err := requireSpaceAdmin(ctx, request, userID); err != nil {
		return StartGitHubConnectionResponse{}, err
	}
	service, err := newGitHubConnectionService(ctx)
	if err != nil {
		return StartGitHubConnectionResponse{}, err
	}
	started, err := service.Start(ctx, onboarding4ovdb.StartRequest{
		ApplicationID: SneatAppApplicationID, UserID: userID, SpaceID: string(request.SpaceID),
	})
	if err != nil {
		return StartGitHubConnectionResponse{}, err
	}
	authorizationURL, err := githubInstallURL(started.State)
	if err != nil {
		return StartGitHubConnectionResponse{}, err
	}
	return StartGitHubConnectionResponse{
		AuthorizationURL: authorizationURL, State: started.State, ExpiresAt: started.ExpiresAt,
	}, nil
}

// errInstallationCheckNotConfigured is the refusal of a host without the OAuth
// client credentials, to connect a repository and to refresh a connection. Space
// admins see the text; do not return it to anyone else.
var errInstallationCheckNotConfigured = fmt.Errorf("GitHub repository connections are not available: this server cannot check who controls "+
	"a GitHub App installation because %s and %s are not set; trying again will not help until the server operator sets both",
	const4ovdb.EnvGitHubOAuthClientID, const4ovdb.EnvGitHubOAuthClientSecret)

// errGitHubConnectionUnavailable names no setting: the caller may not be an admin.
var errGitHubConnectionUnavailable = errors.New("this server cannot complete a GitHub connection now; ask a Space admin or the server operator")

func CompleteGitHubConnection(ctx facade.ContextWithUser, request CompleteGitHubConnectionRequest) (GitHubConnectionResponse, error) {
	if err := request.Validate(); err != nil {
		return GitHubConnectionResponse{}, err
	}
	userID := ctx.User().GetUserID()
	if userID == "" {
		return GitHubConnectionResponse{}, fmt.Errorf("%w: no current user", facade.ErrUnauthorized)
	}
	service, err := newGitHubConnectionService(ctx)
	if err != nil {
		// Only the state says which space this is, and only the service reads it, so
		// the caller is not known to be an admin: the reason goes to the log.
		logus.Errorf(ctx, "OVDB: cannot complete a GitHub connection: %v", err)
		return GitHubConnectionResponse{}, errGitHubConnectionUnavailable
	}
	connection, err := service.Complete(ctx, onboarding4ovdb.CompleteRequest{
		ApplicationID: SneatAppApplicationID, UserID: userID,
		State: request.State, OAuthCode: request.Code,
	})
	return GitHubConnectionResponse{Connection: connection}, err
}

func RefreshGitHubConnection(ctx facade.ContextWithUser, request RefreshGitHubConnectionRequest) (GitHubConnectionResponse, error) {
	if err := request.Validate(); err != nil {
		return GitHubConnectionResponse{}, err
	}
	userID := ctx.User().GetUserID()
	if err := requireSpaceAdmin(ctx, request.SpaceRequest, userID); err != nil {
		return GitHubConnectionResponse{}, err
	}
	connectionID := strings.TrimSpace(request.ConnectionID)
	if connectionID == "" {
		connection, lookupErr := lookupGitHubConnectionForSpace(ctx, SneatAppApplicationID, string(request.SpaceID))
		if errors.Is(lookupErr, connection4ovdb.ErrConnectionNotFound) {
			return GitHubConnectionResponse{}, nil
		}
		if lookupErr != nil {
			return GitHubConnectionResponse{}, fmt.Errorf("read repository connection for Space: %w", lookupErr)
		}
		if connection == nil || strings.TrimSpace(connection.ID) == "" {
			return GitHubConnectionResponse{}, errors.New("stored repository connection has no identity")
		}
		connectionID = connection.ID
	}
	service, err := newGitHubConnectionService(ctx)
	if err != nil {
		return GitHubConnectionResponse{}, err
	}
	connection, err := service.Refresh(ctx, onboarding4ovdb.RefreshRequest{
		ApplicationID: SneatAppApplicationID, SpaceID: string(request.SpaceID), ConnectionID: connectionID,
	})
	return GitHubConnectionResponse{Connection: connection}, err
}

func requireSpaceAdmin(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest, userID string) error {
	if userID == "" {
		return fmt.Errorf("%w: no current user", facade.ErrUnauthorized)
	}
	return runReadonlyOvdbSpaceWorker(ctx, ctx.User(), request,
		func(ctx context.Context, tx dal.ReadTransaction, _ *dal4ovdb.OvdbSpaceWorkerParams) error {
			return checkUserIsSpaceAdmin(ctx, tx, request.SpaceID, userID)
		})
}

func defaultGitHubConnectionService(ctx context.Context) (*onboarding4ovdb.Service, error) {
	store, err := openStore(ctx, dal4ovdb.NewConnectionStore)
	if err != nil {
		return nil, err
	}
	verifier, err := token4ovdb.NewInstallationVerifierFromEnv()
	if err != nil {
		return nil, fmt.Errorf("configure GitHub installation verifier: %w", err)
	}
	if verifier == nil {
		return nil, errInstallationCheckNotConfigured
	}
	minter, minterErr := token4ovdb.NewMinterFromEnv()
	provider, providerErr := onboarding4ovdb.NewGitHubProvider(minter, nil, "")
	service, err := onboarding4ovdb.NewService(store, store, verifier, provider, onboarding4ovdb.InGitDBCLIVersion)
	if err = errors.Join(minterErr, providerErr, err); err != nil {
		return nil, fmt.Errorf("configure GitHub onboarding: %w", err)
	}
	service.AuthorizeSpaceAdmin = func(ctx context.Context, spaceID, userID string) error {
		userCtx := facade.NewContextWithUserID(ctx, userID)
		return requireSpaceAdmin(userCtx, dto4spaceus.SpaceRequest{SpaceID: coretypes.SpaceID(spaceID)}, userID)
	}
	return service, nil
}

func githubInstallURL(state string) (string, error) {
	raw := strings.TrimSpace(os.Getenv(const4ovdb.EnvGitHubAppInstallURL))
	if raw == "" {
		return "", fmt.Errorf("environment variable %s is not set", const4ovdb.EnvGitHubAppInstallURL)
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", fmt.Errorf("environment variable %s must be an absolute HTTPS URL", const4ovdb.EnvGitHubAppInstallURL)
	}
	query := parsed.Query()
	query.Set("state", state)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}
