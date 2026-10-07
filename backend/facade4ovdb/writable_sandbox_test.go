package facade4ovdb

import (
	"context"
	"testing"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/sneat-core-modules/userus/dbo4userus"
	"github.com/sneat-co/sneat-ext-contracts/contactus/contactusmodels/briefs4contactus"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
	"github.com/strongo/strongoapp/person"
	"github.com/strongo/strongoapp/with"
)

func TestRequireRegisteredSandboxOwnerRejectsMissingAnonymousAndMismatchedProfiles(t *testing.T) {
	for _, tc := range []struct {
		name        string
		owner       string
		anonymous   bool
		profile     bool
		contextUser string
		wantErr     bool
	}{
		{name: "missing", owner: "user-a", contextUser: "user-a", wantErr: true},
		{name: "anonymous", owner: "user-a", anonymous: true, profile: true, contextUser: "user-a", wantErr: true},
		{name: "wrong token subject", owner: "user-a", profile: true, contextUser: "user-b", wantErr: true},
		{name: "registered", owner: "user-a", profile: true, contextUser: "user-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
			if tc.profile {
				user := dbo4userus.NewUserEntryWithDbo(tc.owner, &dbo4userus.UserDbo{IsAnonymous: tc.anonymous, ContactBase: briefs4contactus.ContactBase{ContactBrief: briefs4contactus.ContactBrief{Type: briefs4contactus.ContactTypePerson, Gender: dbmodels.GenderUnknown, AgeGroup: dbmodels.AgeGroupAdult, Names: &person.NameFields{FirstName: "Demo"}}, Status: dbmodels.StatusActive}})
				user.Data.CountryID = with.UnknownCountryID
				user.Data.Created = dbmodels.CreatedInfo{Client: dbmodels.RemoteClientInfo{HostOrApp: "unit-test", RemoteAddr: "127.0.0.1"}}
				if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error { return tx.Insert(ctx, user.Record) }); err != nil {
					t.Fatal(err)
				}
			}
			ctx := facade.NewContextWithUserID(facade.WithSneatDB(context.Background(), db), tc.contextUser)
			err := requireRegisteredSandboxOwner(ctx, tc.owner)
			if (tc.wantErr) != (err != nil) {
				t.Fatalf("error=%v wantErr=%v", err, tc.wantErr)
			}
		})
	}
}
