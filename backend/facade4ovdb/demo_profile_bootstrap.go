package facade4ovdb

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/dal-go/record"
	"github.com/sneat-co/sneat-core-modules/auth/facade4auth"
	"github.com/sneat-co/sneat-core-modules/userus/dbo4userus"
	"github.com/sneat-co/sneat-go-core/dto4auth"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/sneat-co/sneat-go-core/models/dbmodels"
	"github.com/sneat-co/sneat-go-core/sneatauth"
	"github.com/strongo/strongoapp/appuser"
	"github.com/strongo/strongoapp/strongoauth"
)

type demoRemoteClientKey struct{}

// WithDemoRemoteClientInfo attaches request-derived audit metadata internally.
// It is deliberately not part of the JSON demo request and cannot carry an
// account identity supplied by a browser or CLI.
func WithDemoRemoteClientInfo(ctx context.Context, client dbmodels.RemoteClientInfo) context.Context {
	return context.WithValue(ctx, demoRemoteClientKey{}, client)
}

func demoRemoteClientInfo(ctx context.Context) (dbmodels.RemoteClientInfo, error) {
	client, ok := ctx.Value(demoRemoteClientKey{}).(dbmodels.RemoteClientInfo)
	if !ok || client.Validate() != nil {
		return dbmodels.RemoteClientInfo{}, errors.New("trusted demo request client metadata is required")
	}
	return client, nil
}

// ensureDemoPlatformProfile only creates a missing canonical Sneat user
// record. It never updates an existing profile, and uses Firebase Admin's
// configured GetUserInfo port to prove the authenticated UID remains enabled.
func ensureDemoPlatformProfile(ctx context.Context, ownerUserID string) error {
	db, err := facade.GetSneatDB(ctx)
	if err != nil {
		return fmt.Errorf("get demo profile database: %w", err)
	}
	user := dbo4userus.NewUserEntry(ownerUserID)
	if err = db.Get(ctx, user.Record); err == nil {
		return nil
	} else if !record.IsNotFound(err) {
		return fmt.Errorf("read demo owner profile: %w", err)
	}
	client, err := demoRemoteClientInfo(ctx)
	if err != nil {
		return err
	}
	userInfo, err := sneatauth.GetUserInfo(ctx, ownerUserID)
	if err != nil || userInfo == nil || userInfo.AuthProviderUserInfo == nil || userInfo.UID != ownerUserID || userInfo.Disabled {
		return errors.New("authenticated Firebase owner cannot be bootstrapped")
	}
	accounts := make([]appuser.AccountKey, 0, len(userInfo.ProviderUserInfo))
	for _, provider := range userInfo.ProviderUserInfo {
		if provider == nil || strongoauth.ValidateAuthProviderID(provider.ProviderID) != nil {
			continue
		}
		// Match the canonical browser initializer: provider accounts are keyed
		// by normalized verified identity email, falling back to phone. Firebase
		// raw UIDs are not a second, incompatible account-key convention.
		accountID := strings.ToLower(strings.TrimSpace(provider.Email))
		if accountID == "" {
			accountID = strings.TrimSpace(provider.PhoneNumber)
		}
		if accountID == "" || strings.Contains(accountID, appuser.AccountKeySeparator) {
			continue
		}
		accounts = append(accounts, appuser.AccountKey{Provider: provider.ProviderID, ID: accountID})
	}
	if len(accounts) == 0 {
		return errors.New("authenticated Firebase owner has no supported provider identity for profile bootstrap")
	}
	// Select the lexical minimum from canonical provider/email-or-phone account
	// keys. This is deterministic across linked Google/GitHub/etc. identities
	// without guessing the current sign-in provider.
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].String() < accounts[j].String() })
	_, err = facade4auth.CreateUserRecords(facade.NewContextWithUserID(ctx, ownerUserID), dto4auth.DataToCreateUser{
		AuthAccount:  accounts[0],
		RemoteClient: client,
	}, false)
	if err != nil {
		return fmt.Errorf("bootstrap demo owner profile: %w", err)
	}
	return nil
}
