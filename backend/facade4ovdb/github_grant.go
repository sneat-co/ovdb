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

// DefaultBranch is used when a grant request does not specify a branch.
const DefaultBranch = "main"

// SetGitHubGrantRequest binds a space to a GitHub repo through a GitHub App installation.
type SetGitHubGrantRequest struct {
	dto4spaceus.SpaceRequest
	// InstallationID is the GitHub App installation ID.
	InstallationID int64 `json:"installationID"`
	// Repo is the GitHub repository in "owner/name" format.
	Repo string `json:"repo"`
	// Branch is the branch the backend is allowed to write to. Default: "main".
	Branch string `json:"branch,omitempty"`
	// Code is the OAuth code from the GitHub App install callback. It is exchanged
	// for a user-to-server token to prove the caller controls the claimed
	// InstallationID + Repo (anti-confused-deputy check, Decision 2). Required.
	Code string `json:"code,omitempty"`
}

// Validate returns an error if the request is not valid.
func (v SetGitHubGrantRequest) Validate() error {
	if err := v.SpaceRequest.Validate(); err != nil {
		return err
	}
	if v.InstallationID <= 0 {
		return validation.NewErrBadRequestFieldValue("installationID", fmt.Sprintf("must be a positive integer, got: %d", v.InstallationID))
	}
	if err := dbo4ovdb.ValidateRepo(v.Repo); err != nil {
		return err
	}
	if branch := strings.TrimSpace(v.Branch); branch != v.Branch {
		return validation.NewErrBadRequestFieldValue("branch", "must not have leading or trailing spaces")
	}
	return nil
}

// GitHubGrantResponse is returned by grant endpoints.
// Grant is nil if the space has no GitHub grant.
type GitHubGrantResponse struct {
	Grant *dbo4ovdb.GitHubGrantDbo `json:"grant"`
}

// Validate returns an error if the response is not valid.
func (v GitHubGrantResponse) Validate() error {
	if v.Grant != nil {
		return v.Grant.Validate()
	}
	return nil
}

// checkUserIsSpaceAdmin verifies the current user has the "admin" role in the
// space's contactus member briefs — the platform's standard space role model.
func checkUserIsSpaceAdmin(ctx context.Context, tx dal.ReadSession, spaceID coretypes.SpaceID, userID string) error {
	if userID == "" {
		return fmt.Errorf("%w: no current user", facade.ErrUnauthorized)
	}
	isAdmin, err := isSpaceAdmin(ctx, tx, spaceID, userID)
	if err != nil {
		return fmt.Errorf("check space admin: %w", err)
	}
	if !isAdmin {
		return fmt.Errorf("%w: only space admins can manage the OVDB GitHub grant", facade.ErrForbidden)
	}
	return nil
}

// SetGitHubGrant creates or updates the GitHub grant of a space. Admins only.
func SetGitHubGrant(ctx facade.ContextWithUser, request SetGitHubGrantRequest) (response GitHubGrantResponse, err error) {
	if err = request.Validate(); err != nil {
		return response, err
	}

	// Admins only, before the check below: its refusals name the operator's settings.
	// The transaction checks again, so that the write cannot outlive the role.
	if err = requireSpaceAdmin(ctx, request.SpaceRequest, ctx.User().GetUserID()); err != nil {
		return response, err
	}

	// Anti-confused-deputy (Decision 2): prove the caller actually controls the
	// client-supplied installationID (and repo) BEFORE writing the grant, so user A
	// cannot bind their space to user B's installation. This is a network call, kept
	// OUTSIDE the Firestore transaction below. Without the GitHub App OAuth client
	// credentials nothing can be proved, so the grant is refused.
	if err = verifyInstallationControl(ctx, request.Code, request.InstallationID, request.Repo); err != nil {
		return response, err
	}

	branch := request.Branch
	if branch == "" {
		branch = DefaultBranch
	}

	err = runOvdbSpaceWorker(ctx, request.SpaceRequest,
		func(ctx facade.ContextWithUser, tx dal.ReadwriteTransaction, params *dal4ovdb.OvdbSpaceWorkerParams) (err error) {
			userID := ctx.User().GetUserID()
			if err = checkUserIsSpaceAdmin(ctx, tx, request.SpaceID, userID); err != nil {
				return err
			}
			grant := dal4ovdb.NewGitHubGrantEntry(request.SpaceID)
			if err = tx.Get(ctx, grant.Record); err != nil && !record.IsNotFound(err) {
				return fmt.Errorf("failed to get GitHub grant record: %w", err)
			}
			now := time.Now()
			if !grant.Record.Exists() {
				grant.Data.CreatedAt = now
				grant.Data.CreatedBy = userID
			}
			grant.Data.UpdatedAt = now
			grant.Data.UpdatedBy = userID
			grant.Data.InstallationID = request.InstallationID
			grant.Data.Repo = request.Repo
			grant.Data.Branch = branch
			grant.Data.Status = dbo4ovdb.GitHubGrantStatusActive
			grant.Data.LastFailure = ""
			if err = grant.Data.Validate(); err != nil {
				return fmt.Errorf("GitHub grant record is not valid: %w", err)
			}
			if err = tx.Set(ctx, grant.Record); err != nil {
				return fmt.Errorf("failed to save GitHub grant record: %w", err)
			}
			response.Grant = grant.Data
			return nil
		},
	)
	return response, err
}

// GetGitHubGrant returns the GitHub grant of a space, or a nil grant if none. Admins only.
func GetGitHubGrant(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (response GitHubGrantResponse, err error) {
	if err = request.Validate(); err != nil {
		return response, err
	}
	err = runReadonlyOvdbSpaceWorker(ctx, ctx.User(), request,
		func(ctx context.Context, tx dal.ReadTransaction, params *dal4ovdb.OvdbSpaceWorkerParams) (err error) {
			userID := params.UserID()
			if err = checkUserIsSpaceAdmin(ctx, tx, request.SpaceID, userID); err != nil {
				return err
			}
			grant := dal4ovdb.NewGitHubGrantEntry(request.SpaceID)
			if err = tx.Get(ctx, grant.Record); err != nil {
				if record.IsNotFound(err) {
					return nil // response.Grant stays nil
				}
				return fmt.Errorf("failed to get GitHub grant record: %w", err)
			}
			response.Grant = grant.Data
			return nil
		},
	)
	return response, err
}

// RevokeGitHubGrant marks the GitHub grant of a space as revoked. Admins only.
//
// Note: revoking the grant does NOT revoke GitHub-side access by itself — the
// user should also uninstall the GitHub App (or remove the repo from the
// installation) on GitHub. The backend stops minting tokens for revoked grants.
func RevokeGitHubGrant(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (response GitHubGrantResponse, err error) {
	if err = request.Validate(); err != nil {
		return response, err
	}
	err = runOvdbSpaceWorker(ctx, request,
		func(ctx facade.ContextWithUser, tx dal.ReadwriteTransaction, params *dal4ovdb.OvdbSpaceWorkerParams) (err error) {
			userID := ctx.User().GetUserID()
			if err = checkUserIsSpaceAdmin(ctx, tx, request.SpaceID, userID); err != nil {
				return err
			}
			grant := dal4ovdb.NewGitHubGrantEntry(request.SpaceID)
			if err = tx.Get(ctx, grant.Record); err != nil {
				if record.IsNotFound(err) {
					return validation.NewBadRequestError(errors.New("space has no GitHub grant to revoke"))
				}
				return fmt.Errorf("failed to get GitHub grant record: %w", err)
			}
			grant.Data.Status = dbo4ovdb.GitHubGrantStatusRevoked
			grant.Data.UpdatedAt = time.Now()
			grant.Data.UpdatedBy = userID
			if err = tx.Set(ctx, grant.Record); err != nil {
				return fmt.Errorf("failed to save GitHub grant record: %w", err)
			}
			response.Grant = grant.Data
			return nil
		},
	)
	return response, err
}
