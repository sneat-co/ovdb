package facade4ovdb

import (
	"context"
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

// The connection flow of the Sneat app gives the same reason before it sends
// the user to GitHub.
func TestStartGitHubConnection_refusesWhenControlCannotBeChecked(t *testing.T) {
	setOAuthEnv(t, "", "")
	mockWorkers(t, new(fakeTx))
	ctx := facade.NewContextWithUserID(facade.WithSneatDB(context.Background(), namedDB{}), adminUserID)
	_, err := StartGitHubConnection(ctx, dto4spaceus.SpaceRequest{SpaceID: testSpaceID})
	assertNamesMissingSettings(t, err)
}
