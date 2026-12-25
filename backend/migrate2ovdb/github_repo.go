package migrate2ovdb

import (
	"context"
	"errors"

	dalgo2ghingitdb "github.com/ingitdb/dalgo2ingitdb4github"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
)

// repoWriter is the write seam over the target GitHub repo. It is satisfied by
// *dalgo2ghingitdb.TreeWriter (atomic one-commit-per-write via the Git Data
// API) and faked in tests.
type repoWriter interface {
	CommitChanges(ctx context.Context, message string, changes []dalgo2ghingitdb.TreeChange) (string, error)
	ListFilesUnder(ctx context.Context, dir string) ([]string, error)
}

// repoReader is the read seam over the target GitHub repo. It is satisfied by
// dalgo2ghingitdb.FileReader and faked in tests.
type repoReader interface {
	ReadFile(ctx context.Context, path string) (content []byte, found bool, err error)
}

// RepoAccess bundles an authenticated writer + reader for a granted repo.
type RepoAccess struct {
	Writer repoWriter
	Reader repoReader
	Owner  string
	Repo   string
	Branch string
}

// NewRepoAccessFromGrant builds authenticated GitHub repo access from an OVDB
// GitHub grant. The token provider (token4ovdb) is plugged into
// dalgo2ingitdb4github's per-request Config.TokenProvider seam, so every GitHub
// call is authorized with a freshly minted, repo-scoped, 1-hour installation
// token — no long-lived secret is held.
//
// grant.Status is expected to be active; the caller (facade) checks it.
func NewRepoAccessFromGrant(grant *dbo4ovdb.GitHubGrantDbo, tokenProvider token4ovdb.TokenProvider) (*RepoAccess, error) {
	owner, repo := dbo4ovdb.SplitRepo(grant.Repo)
	cfg := dalgo2ghingitdb.Config{
		Owner: owner,
		Repo:  repo,
		Ref:   grant.Branch,
		// token4ovdb.TokenProvider's method set satisfies
		// dalgo2ghingitdb.TokenProvider, so it assigns directly — the whole
		// point of the shared Token(ctx)(string,error) seam.
		TokenProvider: tokenProvider,
	}
	writer, writerErr := dalgo2ghingitdb.NewTreeWriter(cfg)
	reader, readerErr := dalgo2ghingitdb.NewGitHubFileReader(cfg)
	if err := errors.Join(writerErr, readerErr); err != nil {
		return nil, err
	}
	return &RepoAccess{
		Writer: writer,
		Reader: reader,
		Owner:  owner,
		Repo:   repo,
		Branch: grant.Branch,
	}, nil
}
