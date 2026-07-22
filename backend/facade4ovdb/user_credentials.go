package facade4ovdb

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/userus/dal4userus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/strongo/validation"
)

// SetUserOvdbCredentialsRequest carries the per-space credentials a user wants to store.
type SetUserOvdbCredentialsRequest struct {
	// SpaceID identifies which space these credentials are for.
	SpaceID coretypes.SpaceID `json:"spaceID"`
	// HostURL is an optional per-user host URL override (e.g. different port-forward).
	// When empty the space grant's HostURL is used.
	HostURL string `json:"hostUrl,omitempty"`
	// Token is the OVDB bearer token. Required, never echoed back in responses.
	Token string `json:"token"`
}

// Validate returns an error if the request is not valid.
func (v SetUserOvdbCredentialsRequest) Validate() error {
	if strings.TrimSpace(string(v.SpaceID)) == "" {
		return validation.NewErrBadRequestFieldValue("spaceID", "must not be empty")
	}
	if strings.TrimSpace(v.Token) == "" {
		return validation.NewErrBadRequestFieldValue("token", "must not be empty")
	}
	if v.HostURL != "" {
		if err := dbo4ovdb.ValidateOvdbHostURL(v.HostURL); err != nil {
			return validation.NewErrBadRequestFieldValue("hostUrl", err.Error())
		}
	}
	return nil
}

// DeleteUserOvdbCredentialsRequest identifies the space whose credentials should be removed.
type DeleteUserOvdbCredentialsRequest struct {
	// SpaceID identifies which space's credentials to delete.
	SpaceID coretypes.SpaceID `json:"spaceID"`
}

// Validate returns an error if the request is not valid.
func (v DeleteUserOvdbCredentialsRequest) Validate() error {
	if strings.TrimSpace(string(v.SpaceID)) == "" {
		return validation.NewErrBadRequestFieldValue("spaceID", "must not be empty")
	}
	return nil
}

// runUserOvdbExtWorker is a seam for testing: replaces dal4userus.RunUserExtWorker.
// (kept package-level so tests can override it without a live DB)
var runUserOvdbExtWorker = func(
	ctx context.Context,
	userID string,
	worker func(ctx context.Context, tx dal.ReadwriteTransaction, param *dal4userus.UserExtWorkerParams[dbo4ovdb.UserOvdbDbo]) error,
) error {
	return dal4userus.RunUserExtWorker[dbo4ovdb.UserOvdbDbo](ctx, userID, const4ovdb.ExtensionID, new(dbo4ovdb.UserOvdbDbo), worker)
}

// SetUserOvdbCredentials stores per-space OVDB credentials in the user's private doc.
// Any authenticated user may call this for their own doc; no space-role check is required
// (users may store creds for spaces they were invited to).
// The token is NEVER copied to space-level records.
func SetUserOvdbCredentials(ctx facade.ContextWithUser, request SetUserOvdbCredentialsRequest) error {
	if err := request.Validate(); err != nil {
		return err
	}
	userID := ctx.User().GetUserID()
	spaceID := string(request.SpaceID)
	return runUserOvdbExtWorker(ctx, userID,
		func(ctx context.Context, tx dal.ReadwriteTransaction, param *dal4userus.UserExtWorkerParams[dbo4ovdb.UserOvdbDbo]) error {
			if err := tx.Get(ctx, param.UserExt.Record); err != nil && !record.IsNotFound(err) {
				return fmt.Errorf("failed to get user OVDB ext record: %w", err)
			}
			if param.UserExt.Data.Credentials == nil {
				param.UserExt.Data.Credentials = make(map[string]*dbo4ovdb.UserOvdbSpaceCredentials)
			}
			existing := param.UserExt.Data.Credentials[spaceID]
			creds := &dbo4ovdb.UserOvdbSpaceCredentials{
				Token:   request.Token,
				HostURL: strings.TrimRight(request.HostURL, "/"),
			}
			if existing != nil {
				// Preserve original creation timestamp on update.
				creds.CreatedAt = existing.CreatedAt
				creds.CreatedBy = existing.CreatedBy
			}
			if creds.CreatedAt.IsZero() {
				creds.CreatedAt = time.Now()
				creds.CreatedBy = userID
			}
			param.UserExt.Data.Credentials[spaceID] = creds
			param.UserExt.Record.MarkAsChanged()
			return nil
		},
	)
}

// DeleteUserOvdbCredentials removes the per-space OVDB credentials from the user's private doc.
// Any authenticated user may call this for their own doc.
func DeleteUserOvdbCredentials(ctx facade.ContextWithUser, request DeleteUserOvdbCredentialsRequest) error {
	if err := request.Validate(); err != nil {
		return err
	}
	userID := ctx.User().GetUserID()
	spaceID := string(request.SpaceID)
	return runUserOvdbExtWorker(ctx, userID,
		func(ctx context.Context, tx dal.ReadwriteTransaction, param *dal4userus.UserExtWorkerParams[dbo4ovdb.UserOvdbDbo]) error {
			if err := tx.Get(ctx, param.UserExt.Record); err != nil {
				if record.IsNotFound(err) {
					return nil // nothing to delete — idempotent
				}
				return fmt.Errorf("failed to get user OVDB ext record: %w", err)
			}
			if _, ok := param.UserExt.Data.Credentials[spaceID]; !ok {
				return nil // nothing to delete — idempotent
			}
			delete(param.UserExt.Data.Credentials, spaceID)
			param.UserExt.Record.MarkAsChanged()
			return nil
		},
	)
}
