package api4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/sneat-co/ovdb/backend/connect4ovdb"
	"github.com/sneat-co/ovdb/backend/facade4ovdb"
	"github.com/sneat-co/sneat-go-core/apicore"
	"github.com/sneat-co/sneat-go-core/apicore/verify"
)

var getRepoSavingService = facade4ovdb.RepoSavingService

type codedErrorDetails struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type codedErrorResponse struct {
	Error codedErrorDetails `json:"error"`
}

type repoSavingSpaceRequest struct {
	SpaceID string `json:"spaceID"`
}

func (repoSavingSpaceRequest) Validate() error { return nil }

type completeRepoSignInRequest struct {
	State          string          `json:"state"`
	Code           string          `json:"code"`
	InstallationID json.RawMessage `json:"installationID,omitempty"`
	SetupAction    string          `json:"setupAction,omitempty"`
}

func (completeRepoSignInRequest) Validate() error { return nil }

type chooseRepoRequest struct {
	SpaceID      string `json:"spaceID"`
	SessionID    string `json:"sessionID"`
	RepositoryID string `json:"repositoryID"`
}

func (chooseRepoRequest) Validate() error { return nil }

func returnRepoSavingJSON(ctx context.Context, w http.ResponseWriter, r *http.Request, err error, response any) {
	if err != nil {
		var reasonErr *connect4ovdb.ReasonError
		if errors.As(err, &reasonErr) {
			writeCodedError(w, reasonErr.HTTPStatus, string(reasonErr.Reason), reasonErr.Error())
			return
		}
		if errors.Is(err, facade4ovdb.ErrRepoSavingNotConfigured) {
			writeCodedError(w, http.StatusServiceUnavailable, string(connect4ovdb.ReasonUnknown), err.Error())
			return
		}
		apicore.ReturnJSON(ctx, w, r, http.StatusOK, err, nil)
		return
	}
	apicore.ReturnJSON(ctx, w, r, http.StatusOK, nil, response)
}

func writeCodedError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(codedErrorResponse{
		Error: codedErrorDetails{
			Code:    code,
			Message: message,
		},
	})
}

func httpGetRepoSaving(w http.ResponseWriter, r *http.Request) {
	ctx, err := verifyRequestAndCreateUserContext(w, r, verify.NoContentAuthRequired)
	if err != nil {
		return
	}
	svc, err := getRepoSavingService()
	if err != nil {
		returnRepoSavingJSON(ctx, w, r, err, nil)
		return
	}
	res, err := svc.Status(ctx, ctx.User().GetUserID(), r.URL.Query().Get("spaceID"))
	returnRepoSavingJSON(ctx, w, r, err, &res)
}

func httpPostStartRepoSaving(w http.ResponseWriter, r *http.Request) {
	var req repoSavingSpaceRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &req)
	if err != nil {
		return
	}
	svc, err := getRepoSavingService()
	if err != nil {
		returnRepoSavingJSON(ctx, w, r, err, nil)
		return
	}
	res, err := svc.Start(ctx, ctx.User().GetUserID(), req.SpaceID)
	returnRepoSavingJSON(ctx, w, r, err, &res)
}

func httpPostCompleteRepoSignIn(w http.ResponseWriter, r *http.Request) {
	var req completeRepoSignInRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &req)
	if err != nil {
		return
	}
	svc, err := getRepoSavingService()
	if err != nil {
		returnRepoSavingJSON(ctx, w, r, err, nil)
		return
	}
	res, err := svc.Complete(ctx, ctx.User().GetUserID(), connect4ovdb.CompleteRequest{
		State:       req.State,
		Code:        req.Code,
		SetupAction: req.SetupAction,
	})
	returnRepoSavingJSON(ctx, w, r, err, &res)
}

func httpGetRepoChoices(w http.ResponseWriter, r *http.Request) {
	ctx, err := verifyRequestAndCreateUserContext(w, r, verify.NoContentAuthRequired)
	if err != nil {
		return
	}
	svc, err := getRepoSavingService()
	if err != nil {
		returnRepoSavingJSON(ctx, w, r, err, nil)
		return
	}
	q := r.URL.Query()
	res, err := svc.RepoChoices(ctx, ctx.User().GetUserID(), q.Get("spaceID"), q.Get("sessionID"))
	returnRepoSavingJSON(ctx, w, r, err, &res)
}

func httpPostChooseRepo(w http.ResponseWriter, r *http.Request) {
	var req chooseRepoRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &req)
	if err != nil {
		return
	}
	svc, err := getRepoSavingService()
	if err != nil {
		returnRepoSavingJSON(ctx, w, r, err, nil)
		return
	}
	res, err := svc.ChooseRepo(ctx, ctx.User().GetUserID(), connect4ovdb.ChooseRequest{
		SpaceID:      req.SpaceID,
		SessionID:    req.SessionID,
		RepositoryID: req.RepositoryID,
	})
	returnRepoSavingJSON(ctx, w, r, err, &res)
}

func httpPostStopRepoSaving(w http.ResponseWriter, r *http.Request) {
	var req repoSavingSpaceRequest
	ctx, err := verifyAuthenticatedRequestAndDecodeBody(w, r, verify.DefaultJsonWithAuthRequired, &req)
	if err != nil {
		return
	}
	svc, err := getRepoSavingService()
	if err != nil {
		returnRepoSavingJSON(ctx, w, r, err, nil)
		return
	}
	res, err := svc.StopSaving(ctx, ctx.User().GetUserID(), req.SpaceID)
	returnRepoSavingJSON(ctx, w, r, err, &res)
}
