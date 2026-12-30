package facade4ovdb

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
)

func setOAuthEnv(t *testing.T, clientID, clientSecret string) {
	t.Helper()
	t.Setenv(const4ovdb.EnvGitHubOAuthClientID, clientID)
	t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, clientSecret)
}

// assertNamesMissingSettings fails unless err tells an operator which settings
// to set and a user that another attempt will not help.
func assertNamesMissingSettings(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected the connection to be refused")
	}
	for _, want := range []string{const4ovdb.EnvGitHubOAuthClientID, const4ovdb.EnvGitHubOAuthClientSecret, "trying again will not help"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
}

// The refusal is about new connections: a grant that exists stays readable and
// can be revoked on a host without the credentials.
func TestExistingGitHubGrant_worksWithoutOAuthCredentials(t *testing.T) {
	setOAuthEnv(t, "", "")
	tx := &fakeTx{grantExists: true, grantData: existingGrant()}
	mockWorkers(t, tx)
	request := dto4spaceus.SpaceRequest{SpaceID: testSpaceID}
	got, err := GetGitHubGrant(ctxWithUser(adminUserID), request)
	if err != nil || got.Grant == nil || got.Grant.Status != dbo4ovdb.GitHubGrantStatusActive {
		t.Fatalf("GetGitHubGrant: %+v, %v", got.Grant, err)
	}
	revoked, err := RevokeGitHubGrant(ctxWithUser(adminUserID), request)
	if err != nil || revoked.Grant.Status != dbo4ovdb.GitHubGrantStatusRevoked {
		t.Fatalf("RevokeGitHubGrant: %+v, %v", revoked.Grant, err)
	}
}

// namedDB is enough of a database to build the connection store; any use of it
// panics.
type namedDB struct{ dal.DB }

func (namedDB) Adapter() dal.Adapter { return dal.NewAdapter("test", "v0") }

func ctxWithNamedDB(userID string) facade.ContextWithUser {
	return facade.NewContextWithUserID(facade.WithSneatDB(context.Background(), namedDB{}), userID)
}

// The connection flow of the Sneat app gives the same reason before it sends
// the user to GitHub.
func TestStartGitHubConnection_refusesWhenControlCannotBeChecked(t *testing.T) {
	setOAuthEnv(t, "", "")
	mockWorkers(t, new(fakeTx))
	_, err := StartGitHubConnection(ctxWithNamedDB(adminUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
	assertNamesMissingSettings(t, err)
}

// Refreshing a connection needs the same settings, so the text must fit a
// repository that is connected already.
func TestRefreshGitHubConnection_reasonFitsExistingConnection(t *testing.T) {
	setOAuthEnv(t, "", "")
	mockWorkers(t, new(fakeTx))
	_, err := RefreshGitHubConnection(ctxWithNamedDB(adminUserID), RefreshGitHubConnectionRequest{
		SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID}, ConnectionID: "connection-1",
	})
	assertNamesMissingSettings(t, err)
	if strings.Contains(err.Error(), "cannot connect") {
		t.Errorf("the reason speaks of a new connection only: %q", err)
	}
}

// Whoever is not known to be a Space admin must not learn the setting names. The
// callback request carries no space, so completing never shows them.
func TestGitHubSettingNames_areShownToAdminsOnly(t *testing.T) {
	for envName, env := range map[string][2]string{"none": {"", ""}, "id only": {"id", ""}} {
		for name, call := range map[string]func() error{
			"start": func() error {
				_, err := StartGitHubConnection(ctxWithNamedDB(plainUserID), dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
				return err
			},
			"refresh": func() error {
				_, err := RefreshGitHubConnection(ctxWithNamedDB(plainUserID), RefreshGitHubConnectionRequest{
					SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID}, ConnectionID: "connection-1",
				})
				return err
			},
			"complete": func() error {
				_, err := CompleteGitHubConnection(ctxWithNamedDB(plainUserID), CompleteGitHubConnectionRequest{State: "s", Code: "c"})
				return err
			},
		} {
			t.Run(name+"/"+envName, func(t *testing.T) {
				setOAuthEnv(t, env[0], env[1])
				mockWorkers(t, new(fakeTx))
				err := call()
				if err == nil || strings.Contains(err.Error(), "OVDB_GITHUB") {
					t.Fatalf("want a refusal without setting names, got: %v", err)
				}
				if name != "complete" && !errors.Is(err, facade.ErrForbidden) {
					t.Errorf("want ErrForbidden, got: %v", err)
				}
			})
		}
	}
}
