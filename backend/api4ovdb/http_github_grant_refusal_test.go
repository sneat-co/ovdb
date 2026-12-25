package api4ovdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

// adminIs answers every membership question with one value.
type adminIs bool

func (a adminIs) IsSpaceAdmin(context.Context, dal.ReadSession, coretypes.SpaceID, string) (bool, error) {
	return bool(a), nil
}

func (adminIs) IsSpaceMember(context.Context, dal.ReadSession, coretypes.SpaceID, string) (bool, error) {
	return true, nil
}

// The real facade and an in-memory database behind the endpoint: an admin gets
// the reason, a member who is not an admin gets 403 and no setting name, and
// neither saves a grant.
func TestHttpPostSetGitHubGrant_refusesWhenControlCannotBeChecked(t *testing.T) {
	const spaceID = coretypes.SpaceID("space1")
	for _, tt := range []struct {
		name   string
		admin  bool
		status int
	}{{"admin", true, http.StatusInternalServerError}, {"member", false, http.StatusForbidden}} {
		t.Run(tt.name, func(t *testing.T) {
			mockVerify(t)
			t.Setenv(const4ovdb.EnvGitHubOAuthClientID, "")
			t.Setenv(const4ovdb.EnvGitHubOAuthClientSecret, "")
			facade4ovdb.ConfigureSpaceMembershipResolver(adminIs(tt.admin))
			t.Cleanup(func() { facade4ovdb.ConfigureSpaceMembershipResolver(nil) })
			db := sneatcoretesting.NewInMemoryTestDB()
			ctx := facade.WithSneatDB(context.Background(), db)
			seedCataloguePersistence(t, ctx, db, "user1", spaceID)
			key := dal4ovdb.NewGitHubGrantEntry(spaceID).Record.Key()
			if err := db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
				return tx.Delete(ctx, key)
			}); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v0/ovdb/set_github_grant",
				strings.NewReader(`{"spaceID":"space1","installationID":42,"repo":"owner/repo"}`)).WithContext(ctx)
			w := httptest.NewRecorder()

			httpPostSetGitHubGrant(w, req)

			var body struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if w.Code != tt.status {
				t.Errorf("status %d, want %d: %s", w.Code, tt.status, body.Error.Message)
			}
			for _, text := range []string{const4ovdb.EnvGitHubOAuthClientID, "trying again will not help"} {
				if strings.Contains(body.Error.Message, text) != tt.admin {
					t.Errorf("message %q: contains %q is not %v", body.Error.Message, text, tt.admin)
				}
			}
			grant := dal4ovdb.NewGitHubGrantEntry(spaceID)
			if err := db.Get(ctx, grant.Record); !record.IsNotFound(err) {
				t.Errorf("a grant was saved: %+v, %v", grant.Data, err)
			}
		})
	}
}
