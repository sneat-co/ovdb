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

// A host that cannot check who controls an installation must not bind one, for
// a Space admin too, whether or not the caller supplied a code.
func TestSetGitHubGrant_refusesWhenControlCannotBeChecked(t *testing.T) {
	for _, tt := range []struct {
		name string
		tx   *fakeTx
		code string
	}{
		{"new grant without a code", &fakeTx{}, ""},
		{"new grant with a code", &fakeTx{}, "install-code"},
		{"existing grant", &fakeTx{grantExists: true, grantData: existingGrant()}, "install-code"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setOAuthEnv(t, "", "")
			mockWorkers(t, tt.tx)
			response, err := SetGitHubGrant(ctxWithUser(adminUserID), SetGitHubGrantRequest{
				SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
				InstallationID: 42,
				Repo:           "owner/repo",
				Code:           tt.code,
			})
			assertNamesMissingSettings(t, err)
			if response.Grant != nil || len(tt.tx.setRecords) != 0 {
				t.Errorf("a grant was saved: response=%+v, records=%d", response.Grant, len(tt.tx.setRecords))
			}
		})
	}
}

// Setting one of the two credentials is not enough.
func TestSetGitHubGrant_refusesHalfConfiguredCheck(t *testing.T) {
	for name, env := range map[string][2]string{"id only": {"id", ""}, "secret only": {"", "secret"}} {
		t.Run(name, func(t *testing.T) {
			setOAuthEnv(t, env[0], env[1])
			tx := &fakeTx{}
			mockWorkers(t, tx)
			_, err := SetGitHubGrant(ctxWithUser(adminUserID), SetGitHubGrantRequest{
				SpaceRequest:   dto4spaceus.SpaceRequest{SpaceID: testSpaceID},
				InstallationID: 42,
				Repo:           "owner/repo",
				Code:           "install-code",
			})
			assertNamesMissingSettings(t, err)
			if len(tx.setRecords) != 0 {
				t.Errorf("a grant was saved: records=%d", len(tx.setRecords))
			}
		})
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
			"set grant": func() error {
				_, err := SetGitHubGrant(ctxWithNamedDB(plainUserID), SetGitHubGrantRequest{
					SpaceRequest: dto4spaceus.SpaceRequest{SpaceID: testSpaceID}, InstallationID: 42, Repo: "owner/repo", Code: "code",
				})
				return err
			},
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
