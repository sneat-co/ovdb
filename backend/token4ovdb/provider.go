package token4ovdb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/facade"
)

// maxLastFailureLen caps the LastFailure reason persisted on a broken grant so a
// verbose GitHub error body can never bloat the control-plane doc.
const maxLastFailureLen = 500

// getSneatDB is a seam for testing.
var getSneatDB = facade.GetSneatDB

// Provider returns a TokenProvider that mints installation tokens for the
// GitHub grant of the given space. The returned provider satisfies the
// Token(ctx) (string, error) seam of dalgo2ingitdb4github, so it can be
// injected there once that module's TokenProvider seam lands.
func (m *Minter) Provider(spaceID coretypes.SpaceID) TokenProvider {
	return spaceTokenProvider{minter: m, spaceID: spaceID}
}

type spaceTokenProvider struct {
	minter  *Minter
	spaceID coretypes.SpaceID
}

// Token loads the space's GitHub grant and mints (or returns a cached)
// installation token scoped to the grant's repo with contents permission.
func (p spaceTokenProvider) Token(ctx context.Context) (string, error) {
	db, err := getSneatDB(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get sneat db: %w", err)
	}
	grant := dal4ovdb.NewGitHubGrantEntry(p.spaceID)
	if err = db.Get(ctx, grant.Record); err != nil {
		if record.IsNotFound(err) {
			return "", fmt.Errorf("space %s has no OVDB GitHub grant", p.spaceID)
		}
		return "", fmt.Errorf("failed to get OVDB GitHub grant of space %s: %w", p.spaceID, err)
	}
	if grant.Data.Status != dbo4ovdb.GitHubGrantStatusActive {
		return "", fmt.Errorf("OVDB GitHub grant of space %s is not active: status=%s", p.spaceID, grant.Data.Status)
	}
	token, err := p.minter.InstallationToken(ctx, grant.Data.InstallationID, grant.Data.Repo)
	if err != nil {
		// Lazy failure is authoritative (Decision 3.3 / Decision 6): if GitHub
		// says our access is gone (401/403/404 — app uninstalled, suspended, or
		// repo removed) mark the grant "broken" with a LastFailure so the storage
		// settings UI can surface "Sneat lost access". Best-effort: a failure to
		// persist the hint must never mask the original GitHub error, and a
		// transient error (5xx / rate limit / network) must NOT flip the grant.
		var tokErr *InstallationTokenError
		if errors.As(err, &tokErr) && tokErr.IsGrantRevoked() {
			markGrantBroken(ctx, db, p.spaceID, tokErr.Error())
		}
		return "", err
	}
	return token, nil
}

// markGrantBroken best-effort flips a space's GitHub grant to "broken" with a
// short failure reason. It only downgrades an *active* grant (so it never
// clobbers an explicit "revoked" set by an admin, nor rewrites an already-broken
// one), and it swallows its own errors: surfacing the original GitHub failure to
// the caller matters more than persisting the status hint.
func markGrantBroken(ctx context.Context, db dal.DB, spaceID coretypes.SpaceID, reason string) {
	if db == nil {
		return
	}
	// Firestore refuses a string that is not valid UTF-8, such as one that was cut
	// within a character.
	reason = strings.ToValidUTF8(reason[:min(len(reason), maxLastFailureLen)], "")
	_ = db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		grant := dal4ovdb.NewGitHubGrantEntry(spaceID)
		if err := tx.Get(ctx, grant.Record); err != nil {
			return err
		}
		if grant.Data.Status != dbo4ovdb.GitHubGrantStatusActive {
			return nil // don't clobber a revoked/already-broken grant
		}
		grant.Data.Status = dbo4ovdb.GitHubGrantStatusBroken
		grant.Data.LastFailure = reason
		grant.Data.UpdatedAt = time.Now()
		return tx.Set(ctx, grant.Record)
	})
}

// defaultMinter is a process-wide Minter lazily built from env vars.
var defaultMinter = sync.OnceValues(newDefaultMinter)

func newDefaultMinter() (*Minter, error) { return NewMinterFromEnv() }

// Provider returns a TokenProvider for the given space using the default
// Minter configured from the OVDB_GITHUB_APP_ID & OVDB_GITHUB_APP_PRIVATE_KEY
// environment variables.
func Provider(spaceID coretypes.SpaceID) (TokenProvider, error) {
	minter, err := defaultMinter()
	if err != nil {
		return nil, err
	}
	return minter.Provider(spaceID), nil
}
