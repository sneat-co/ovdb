package facade4ovdb

import (
	"context"
	"errors"
	"testing"

	"github.com/dal-go/dalgo/adapters/dalgo2memory"
	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/sneat-core-modules/userus/dbo4userus"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
	"github.com/sneat-co/sneat-go-core/sneatauth"
	"github.com/strongo/strongoapp/appuser"
)

func trustedDemoProfileContext(db dal.DB) context.Context {
	ctx := facade.WithSneatDB(context.Background(), db)
	return WithDemoRemoteClientInfo(ctx, dbmodels.RemoteClientInfo{HostOrApp: "cloud.openvaultdb.com", RemoteAddr: "127.0.0.1"})
}

func mockDemoFirebaseUser(t *testing.T, user *sneatauth.AuthUserInfo, err error) *int {
	t.Helper()
	original := sneatauth.GetUserInfo
	calls := 0
	sneatauth.GetUserInfo = func(context.Context, string) (*sneatauth.AuthUserInfo, error) {
		calls++
		return user, err
	}
	t.Cleanup(func() { sneatauth.GetUserInfo = original })
	return &calls
}

func validDemoFirebaseUser(uid string) *sneatauth.AuthUserInfo {
	return &sneatauth.AuthUserInfo{
		AuthProviderUserInfo: &sneatauth.AuthProviderUserInfo{UID: uid, ProviderID: "firebase", Email: "owner@example.test", DisplayName: "Demo Owner"},
		EmailVerified:        true,
		ProviderUserInfo:     []*sneatauth.AuthProviderUserInfo{{UID: "google-subject", ProviderID: "google.com", Email: "owner@example.test"}},
	}
}

func TestEnsureDemoPlatformProfileCreatesCanonicalFreshProfile(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	owner := "fresh-demo-owner"
	calls := mockDemoFirebaseUser(t, validDemoFirebaseUser(owner), nil)
	if err := ensureDemoPlatformProfile(trustedDemoProfileContext(db), owner); err != nil {
		t.Fatal(err)
	}
	if *calls == 0 {
		t.Fatal("expected trusted Firebase lookup for a fresh profile")
	}
	user := dbo4userus.NewUserEntry(owner)
	if err := db.Get(context.Background(), user.Record); err != nil {
		t.Fatal(err)
	}
	if user.Data.Status != "active" || user.Data.Created.Client.HostOrApp != "cloud.openvaultdb.com" || user.Data.Email != "owner@example.test" {
		t.Fatalf("canonical profile=%+v", user.Data)
	}
}

func TestEnsureDemoPlatformProfileRefusesMissingMetadataDisabledAndMismatchedUsers(t *testing.T) {
	tests := []struct {
		name string
		ctx  func(dal.DB) context.Context
		user *sneatauth.AuthUserInfo
	}{
		{"missing trusted metadata", func(db dal.DB) context.Context { return facade.WithSneatDB(context.Background(), db) }, validDemoFirebaseUser("owner")},
		{"disabled Firebase user", trustedDemoProfileContext, &sneatauth.AuthUserInfo{AuthProviderUserInfo: &sneatauth.AuthProviderUserInfo{UID: "owner"}, Disabled: true}},
		{"mismatched Firebase UID", trustedDemoProfileContext, validDemoFirebaseUser("different-owner")},
		{"no supported linked provider", trustedDemoProfileContext, &sneatauth.AuthUserInfo{AuthProviderUserInfo: &sneatauth.AuthProviderUserInfo{UID: "owner"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
			mockDemoFirebaseUser(t, tt.user, nil)
			if err := ensureDemoPlatformProfile(tt.ctx(db), "owner"); err == nil {
				t.Fatal("unsafe profile bootstrap succeeded")
			}
			user := dbo4userus.NewUserEntry("owner")
			if err := db.Get(context.Background(), user.Record); err == nil {
				t.Fatal("unsafe profile bootstrap wrote a user record")
			}
		})
	}
}

func TestEnsureDemoPlatformProfileSelectsDeterministicLinkedProvider(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	owner := "linked-demo-owner"
	userInfo := validDemoFirebaseUser(owner)
	userInfo.ProviderUserInfo = append(userInfo.ProviderUserInfo,
		&sneatauth.AuthProviderUserInfo{UID: "github-subject", ProviderID: "github.com", Email: "github@example.test"},
	)
	mockDemoFirebaseUser(t, userInfo, nil)
	if err := ensureDemoPlatformProfile(trustedDemoProfileContext(db), owner); err != nil {
		t.Fatal(err)
	}
	user := dbo4userus.NewUserEntry(owner)
	if err := db.Get(context.Background(), user.Record); err != nil {
		t.Fatal(err)
	}
	want := appuser.AccountKey{Provider: "github.com", ID: "github@example.test"}.String()
	if len(user.Data.Accounts) != 1 || user.Data.Accounts[0] != want {
		t.Fatalf("linked provider account=%v, want %q", user.Data.Accounts, want)
	}
}

func TestEnsureDemoPlatformProfileLeavesExistingProfileUntouched(t *testing.T) {
	db := dalgo2memory.New(dalgo2memory.FirestoreProfile())
	owner := "existing-demo-owner"
	mockDemoFirebaseUser(t, validDemoFirebaseUser(owner), nil)
	ctx := trustedDemoProfileContext(db)
	if err := ensureDemoPlatformProfile(ctx, owner); err != nil {
		t.Fatal(err)
	}
	user := dbo4userus.NewUserEntry(owner)
	if err := db.Get(context.Background(), user.Record); err != nil {
		t.Fatal(err)
	}
	originalTitle := user.Data.Title
	original := sneatauth.GetUserInfo
	sneatauth.GetUserInfo = func(context.Context, string) (*sneatauth.AuthUserInfo, error) {
		return nil, errors.New("must not be called for existing profile")
	}
	t.Cleanup(func() { sneatauth.GetUserInfo = original })
	if err := ensureDemoPlatformProfile(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if user.Data.Title != originalTitle {
		t.Fatalf("existing profile changed: %+v", user.Data)
	}
}
