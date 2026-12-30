package facade4ovdb

import (
	"context"
	"fmt"

	"github.com/dal-go/dalgo/dal"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dto4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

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

// GetGitHubGrant returns the GitHub grant of a space, or a nil grant if none. Admins only.
func GetGitHubGrant(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (response GitHubGrantResponse, err error) {
	response.Grant, err = gitHubGrants.load(ctx, request, checkUserIsSpaceAdmin)
	return response, err
}

// RevokeGitHubGrant marks the GitHub grant of a space as revoked. Admins only.
//
// Note: revoking the grant does NOT revoke GitHub-side access by itself — the
// user should also uninstall the GitHub App (or remove the repo from the
// installation) on GitHub. The backend stops minting tokens for revoked grants.
func RevokeGitHubGrant(ctx facade.ContextWithUser, request dto4spaceus.SpaceRequest) (response GitHubGrantResponse, err error) {
	response.Grant, err = gitHubGrants.revoke(ctx, request)
	return response, err
}
