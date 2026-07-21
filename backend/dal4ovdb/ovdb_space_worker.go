package dal4ovdb

import (
	"context"
	"fmt"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dal4spaceus"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/facade"
)

// OvdbSpaceWorkerParams passes data to an OVDB space worker.
type OvdbSpaceWorkerParams = dal4spaceus.ModuleSpaceWorkerParams[*dbo4ovdb.OvdbSpaceDbo]

// seam vars for testing
var (
	runReadonlyModuleSpaceWorker    = dal4spaceus.RunReadonlyModuleSpaceWorker[*dbo4ovdb.OvdbSpaceDbo]
	runModuleSpaceWorkerWithUserCtx = dal4spaceus.RunModuleSpaceWorkerWithUserCtx[*dbo4ovdb.OvdbSpaceDbo]
)

// OvdbModuleWorker is a function that does work within an OVDB space transaction.
type OvdbModuleWorker = func(ctx facade.ContextWithUser, tx dal.ReadwriteTransaction, params *OvdbSpaceWorkerParams) (err error)

// RunReadonlyOvdbSpaceWorker executes an OVDB space worker in a readonly transaction.
func RunReadonlyOvdbSpaceWorker(
	ctx context.Context,
	userCtx facade.UserContext,
	request dto4spaceus.SpaceRequest,
	worker func(ctx context.Context, tx dal.ReadTransaction, params *OvdbSpaceWorkerParams) (err error),
) error {
	return runReadonlyModuleSpaceWorker(ctx, userCtx, request, const4ovdb.ExtensionID, new(dbo4ovdb.OvdbSpaceDbo), worker)
}

// RunOvdbSpaceWorker executes an OVDB space worker in a read-write transaction,
// verifying (via dal4spaceus.RunModuleSpaceWorkerWithUserCtx) that the current
// user is a member of the space.
func RunOvdbSpaceWorker(
	ctx facade.ContextWithUser,
	request dto4spaceus.SpaceRequest,
	worker OvdbModuleWorker,
) (err error) {
	err = runModuleSpaceWorkerWithUserCtx(ctx, request.SpaceID, const4ovdb.ExtensionID, new(dbo4ovdb.OvdbSpaceDbo), worker)
	if err != nil {
		return fmt.Errorf("failed in RunModuleSpaceWorkerWithUserCtx(): %w", err)
	}
	return err
}
