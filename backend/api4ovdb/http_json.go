package api4ovdb

import (
	"net/http"

	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/apicore"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

// servePost decodes the body of an authenticated request, calls the facade and
// returns its response as JSON.
func servePost[Q any, P interface {
	*Q
	facade.Request
}, A any](w http.ResponseWriter, r *http.Request, call func(facade.ContextWithUser, Q) (A, error)) {
	var request Q
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, P(&request))
	if err != nil {
		return
	}
	response, err := call(ctx, request)
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}

// serveSpaceGet calls the facade for the space in the `spaceID` query parameter
// of an authenticated request.
func serveSpaceGet[A any](w http.ResponseWriter, r *http.Request, call func(facade.ContextWithUser, dto4spaceus.SpaceRequest) (A, error)) {
	ctx, err := verifyRequestAndCreateUserContext(w, r, verify.NoContentAuthRequired)
	if err != nil {
		return
	}
	response, err := call(ctx, dto4spaceus.SpaceRequest{SpaceID: coretypes.SpaceID(r.URL.Query().Get("spaceID"))})
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, &response)
}
