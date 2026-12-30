package facade4ovdb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
	"github.com/strongo/strongoapp/with"
	"github.com/strongo/validation"
)

// spaceGrants reads and changes the grants of one kind. A space has at most one
// grant of a kind.
type spaceGrants[D interface{ Validate() error }] struct {
	name     string
	newEntry func(coretypes.SpaceID) record.DataWithID[string, D]
	fields   func(D) grantFields
	onRevoke func(D)
}

// grantFields are the fields that grants of all kinds have.
type grantFields struct {
	created     *with.CreatedFields
	updated     *with.UpdatedFields
	status      *string
	lastFailure *string
}

var gitHubGrants = spaceGrants[*dbo4ovdb.GitHubGrantDbo]{
	name:     "GitHub",
	newEntry: dal4ovdb.NewGitHubGrantEntry,
	fields: func(v *dbo4ovdb.GitHubGrantDbo) grantFields {
		return grantFields{&v.CreatedFields, &v.UpdatedFields, &v.Status, &v.LastFailure}
	},
	onRevoke: func(v *dbo4ovdb.GitHubGrantDbo) {
		v.AutoSave = false
	},
}

var serverGrants = spaceGrants[*dbo4ovdb.ServerGrantDbo]{
	name:     "server",
	newEntry: dal4ovdb.NewServerGrantEntry,
	fields: func(v *dbo4ovdb.ServerGrantDbo) grantFields {
		return grantFields{&v.CreatedFields, &v.UpdatedFields, &v.Status, &v.LastFailure}
	},
}

// get reads the grant of a space. A missing grant is not an error: then the
// record of the entry does not exist.
func (g spaceGrants[D]) get(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID) (record.DataWithID[string, D], error) {
	grant := g.newEntry(spaceID)
	if err := tx.Get(ctx, grant.Record); err != nil && !record.IsNotFound(err) {
		return grant, fmt.Errorf("failed to get %s grant record: %w", g.name, err)
	}
	return grant, nil
}

// authorizer returns an error unless the user has access to the grants of a space.
type authorizer = func(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, userID string) error

// load returns the grant of a space, or the zero value if it has none.
func (g spaceGrants[D]) load(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest, authorize authorizer) (data D, err error) {
	if err = request.Validate(); err != nil {
		return data, err
	}
	err = runReadonlyOvdbSpaceWorker(ctx, ctx.User(), request,
		func(ctx context.Context, tx dal.ReadTransaction, params *dal4ovdb.OvdbSpaceWorkerParams) error {
			if err := authorize(ctx, tx, request.SpaceID, params.UserID()); err != nil {
				return err
			}
			grant, err := g.get(ctx, tx, request.SpaceID)
			if err == nil && grant.Record.Exists() {
				data = grant.Data
			}
			return err
		},
	)
	return data, err
}

// change lets a space admin change the grant and saves it.
func (g spaceGrants[D]) change(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest, change func(grant record.DataWithID[string, D]) error) (data D, err error) {
	if err = request.Validate(); err != nil {
		return data, err
	}
	err = runOvdbSpaceWorker(ctx, request,
		func(ctx facade.ContextWithUser, tx dal.ReadwriteTransaction, _ *dal4ovdb.OvdbSpaceWorkerParams) error {
			userID := ctx.User().GetUserID()
			if err := checkUserIsSpaceAdmin(ctx, tx, request.SpaceID, userID); err != nil {
				return err
			}
			grant, err := g.get(ctx, tx, request.SpaceID)
			if err != nil {
				return err
			}
			now, fields := time.Now(), g.fields(grant.Data)
			if !grant.Record.Exists() {
				fields.created.CreatedAt, fields.created.CreatedBy = now, userID
			}
			fields.updated.UpdatedAt, fields.updated.UpdatedBy = now, userID
			if err = change(grant); err != nil {
				return err
			}
			if err = tx.Set(ctx, grant.Record); err != nil {
				return fmt.Errorf("failed to save %s grant record: %w", g.name, err)
			}
			data = grant.Data
			return nil
		},
	)
	return data, err
}

// set creates the grant or updates it, and makes it active.
func (g spaceGrants[D]) set(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest, fill func(D)) (D, error) {
	return g.change(ctx, request, func(grant record.DataWithID[string, D]) error {
		fill(grant.Data)
		fields := g.fields(grant.Data)
		*fields.status, *fields.lastFailure = dbo4ovdb.GrantStatusActive, ""
		if err := grant.Data.Validate(); err != nil {
			return fmt.Errorf("%s grant record is not valid: %w", g.name, err)
		}
		return nil
	})
}

// revoke marks the grant as revoked and keeps its record.
func (g spaceGrants[D]) revoke(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (D, error) {
	return g.change(ctx, request, func(grant record.DataWithID[string, D]) error {
		if !grant.Record.Exists() {
			return validation.NewBadRequestError(errors.New("space has no " + g.name + " grant to revoke"))
		}
		*g.fields(grant.Data).status = dbo4ovdb.GrantStatusRevoked
		if g.onRevoke != nil {
			g.onRevoke(grant.Data)
		}
		return nil
	})
}
