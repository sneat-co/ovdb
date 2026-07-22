package facade4ovdb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/strongo/validation"
)

// checkUserIsSpaceMember verifies the current user is a member of the space
// (has a contact brief in the space's contactus record — any role).
// Used for read-only access to control-plane metadata that Firestore rules
// already expose to every space member: the OVDB-server grant doc holds no
// secrets, and invited non-admin members need its hostUrl and databaseId to
// connect with their own private token.
func checkUserIsSpaceMember(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, userID string) error {
	if userID == "" {
		return fmt.Errorf("%w: no current user", facade.ErrUnauthorized)
	}
	isMember, err := isSpaceMember(ctx, tx, spaceID, userID)
	if err != nil {
		return fmt.Errorf("check space membership: %w", err)
	}
	if !isMember {
		return fmt.Errorf("%w: only space members can view the OVDB server grant", facade.ErrUnauthorized)
	}
	return nil
}

// SetServerGrantRequest binds a space to an OpenVaultDB server database.
type SetServerGrantRequest struct {
	dto4spaceus.SpaceRequest
	// HostURL is the base URL of the OVDB server, e.g. http://127.0.0.1:6832.
	HostURL string `json:"hostUrl"`
	// DatabaseID is the OVDB database name, e.g. "mydb".
	DatabaseID string `json:"databaseId"`
}

// Validate returns an error if the request is not valid.
func (v SetServerGrantRequest) Validate() error {
	if err := v.SpaceRequest.Validate(); err != nil {
		return err
	}
	if err := dbo4ovdb.ValidateOvdbHostURL(v.HostURL); err != nil {
		return validation.NewErrBadRequestFieldValue("hostUrl", err.Error())
	}
	if err := dbo4ovdb.ValidateOvdbDatabaseID(v.DatabaseID); err != nil {
		return validation.NewErrBadRequestFieldValue("databaseId", err.Error())
	}
	return nil
}

// ServerGrantResponse is returned by server grant endpoints.
// Grant is nil if the space has no server grant.
type ServerGrantResponse struct {
	Grant *dbo4ovdb.ServerGrantDbo `json:"grant"`
}

// Validate returns an error if the response is not valid.
func (v ServerGrantResponse) Validate() error {
	if v.Grant != nil {
		return v.Grant.Validate()
	}
	return nil
}

// SetServerGrant creates or updates the OVDB-server grant of a space. Admins only.
// The hostUrl is normalized (trailing slash trimmed) before storage.
func SetServerGrant(ctx facade.ContextWithUser, request SetServerGrantRequest) (response ServerGrantResponse, err error) {
	if err = request.Validate(); err != nil {
		return response, err
	}

	// Normalize: trim trailing slash from hostUrl before persisting.
	hostURL := strings.TrimRight(request.HostURL, "/")

	err = runOvdbSpaceWorker(ctx, request.SpaceRequest,
		func(ctx facade.ContextWithUser, tx dal.ReadwriteTransaction, params *dal4ovdb.OvdbSpaceWorkerParams) (err error) {
			userID := ctx.User().GetUserID()
			if err = checkUserIsSpaceAdmin(ctx, tx, request.SpaceID, userID); err != nil {
				return err
			}
			grant := dal4ovdb.NewServerGrantEntry(request.SpaceID)
			if err = tx.Get(ctx, grant.Record); err != nil && !record.IsNotFound(err) {
				return fmt.Errorf("failed to get server grant record: %w", err)
			}
			now := time.Now()
			if !grant.Record.Exists() {
				grant.Data.CreatedAt = now
				grant.Data.CreatedBy = userID
			}
			grant.Data.UpdatedAt = now
			grant.Data.UpdatedBy = userID
			grant.Data.HostURL = hostURL
			grant.Data.DatabaseID = request.DatabaseID
			grant.Data.Status = dbo4ovdb.GrantStatusActive
			grant.Data.LastFailure = ""
			if err = grant.Data.Validate(); err != nil {
				return fmt.Errorf("server grant record is not valid: %w", err)
			}
			if err = tx.Set(ctx, grant.Record); err != nil {
				return fmt.Errorf("failed to save server grant record: %w", err)
			}
			response.Grant = grant.Data
			return nil
		},
	)
	return response, err
}

// GetServerGrant returns the OVDB-server grant of a space, or a nil grant if none.
// Readable by ANY space member (not just admins): non-admin members need the
// grant's hostUrl + databaseId to connect with their own private token, and the
// doc is control-plane metadata with no secrets (Firestore rules already allow
// every member to read it directly). Set/Revoke remain admin-only.
func GetServerGrant(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (response ServerGrantResponse, err error) {
	if err = request.Validate(); err != nil {
		return response, err
	}
	err = runReadonlyOvdbSpaceWorker(ctx, ctx.User(), request,
		func(ctx context.Context, tx dal.ReadTransaction, params *dal4ovdb.OvdbSpaceWorkerParams) (err error) {
			userID := params.UserID()
			if err = checkUserIsSpaceMember(ctx, tx, request.SpaceID, userID); err != nil {
				return err
			}
			grant := dal4ovdb.NewServerGrantEntry(request.SpaceID)
			if err = tx.Get(ctx, grant.Record); err != nil {
				if record.IsNotFound(err) {
					return nil // response.Grant stays nil
				}
				return fmt.Errorf("failed to get server grant record: %w", err)
			}
			response.Grant = grant.Data
			return nil
		},
	)
	return response, err
}

// RevokeServerGrant marks the OVDB-server grant of a space as revoked. Admins only.
// The grant doc is kept; status is set to revoked.
func RevokeServerGrant(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (response ServerGrantResponse, err error) {
	if err = request.Validate(); err != nil {
		return response, err
	}
	err = runOvdbSpaceWorker(ctx, request,
		func(ctx facade.ContextWithUser, tx dal.ReadwriteTransaction, params *dal4ovdb.OvdbSpaceWorkerParams) (err error) {
			userID := ctx.User().GetUserID()
			if err = checkUserIsSpaceAdmin(ctx, tx, request.SpaceID, userID); err != nil {
				return err
			}
			grant := dal4ovdb.NewServerGrantEntry(request.SpaceID)
			if err = tx.Get(ctx, grant.Record); err != nil {
				if record.IsNotFound(err) {
					return validation.NewBadRequestError(errors.New("space has no server grant to revoke"))
				}
				return fmt.Errorf("failed to get server grant record: %w", err)
			}
			grant.Data.Status = dbo4ovdb.GrantStatusRevoked
			grant.Data.UpdatedAt = time.Now()
			grant.Data.UpdatedBy = userID
			if err = tx.Set(ctx, grant.Record); err != nil {
				return fmt.Errorf("failed to save server grant record: %w", err)
			}
			response.Grant = grant.Data
			return nil
		},
	)
	return response, err
}
