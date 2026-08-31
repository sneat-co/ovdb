package export4ovdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-github/v88/github"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
)

type TokenSource func(context.Context, int64, string, map[string]string) (string, error)

type GitHubProvider struct {
	Minter     TokenSource
	Client     *http.Client
	APIBaseURL string
}

func NewGitHubProvider(minter TokenSource, client *http.Client, baseURL string) (*GitHubProvider, error) {
	if minter == nil {
		return nil, errors.New("installation token minter is required")
	}
	if client == nil {
		client = http.DefaultClient
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.github.com"
	}
	return &GitHubProvider{Minter: minter, Client: client, APIBaseURL: strings.TrimRight(baseURL, "/")}, nil
}

func (p *GitHubProvider) client(ctx context.Context, c *connection4ovdb.Connection) (*github.Client, error) {
	token, err := p.Minter(ctx, c.InstallationID, c.Owner+"/"+c.Name, map[string]string{"contents": "write", "pull_requests": "write"})
	if err != nil {
		return nil, fmt.Errorf("mint export installation token: %w", err)
	}
	options := []github.ClientOptionsFunc{github.WithHTTPClient(p.Client), github.WithAuthToken(token)}
	if p.APIBaseURL != "https://api.github.com" {
		base := p.APIBaseURL + "/"
		options = append(options, github.WithURLs(&base, &base))
	}
	return github.NewClient(options...)
}

func (p *GitHubProvider) CreateExport(ctx context.Context, c *connection4ovdb.Connection, s Snapshot, idempotencyKey string) (Receipt, error) {
	if err := s.Validate(); err != nil {
		return Receipt{}, err
	}
	if c == nil {
		return Receipt{}, errors.New("connection is required")
	}
	client, err := p.client(ctx, c)
	if err != nil {
		return Receipt{}, err
	}
	repo := c.Name
	inspected, _, err := client.Repositories.Get(ctx, c.Owner, repo)
	if err != nil {
		return Receipt{}, fmt.Errorf("inspect export repository: %w", err)
	}
	if !inspected.GetPrivate() {
		return Receipt{}, fmt.Errorf("%w: repository must be private", ErrExportDisconnected)
	}
	if c.RepositoryID > 0 && inspected.GetID() != c.RepositoryID {
		return Receipt{}, fmt.Errorf("%w: repository identity changed", ErrExportDisconnected)
	}
	ref, _, err := client.Git.GetRef(ctx, c.Owner, repo, "heads/"+c.Branch)
	if err != nil {
		return Receipt{}, fmt.Errorf("read export base head: %w", err)
	}
	base := ref.GetObject().GetSHA()
	if base == "" {
		return Receipt{}, ErrExportConflict
	}
	commit, _, err := client.Git.GetCommit(ctx, c.Owner, repo, base)
	if err != nil {
		return Receipt{}, fmt.Errorf("read export base commit: %w", err)
	}
	treeSHA := commit.GetTree().GetSHA()
	entries, _, err := client.Git.GetTree(ctx, c.Owner, repo, treeSHA, true)
	if err != nil {
		return Receipt{}, fmt.Errorf("read export base tree: %w", err)
	}
	prefix := "sneat/spaces/" + s.SpaceID + "/"
	for _, e := range entries.Entries {
		if strings.HasPrefix(e.GetPath(), prefix) {
			return Receipt{}, fmt.Errorf("%w: target subtree already exists", ErrExportConflict)
		}
	}
	changes := make([]*github.TreeEntry, 0, len(s.Files))
	for _, f := range s.Files {
		if !strings.HasPrefix(f.Path, prefix) {
			return Receipt{}, fmt.Errorf("%w: file %q is outside requested Space", ErrExportConflict, f.Path)
		}
		changes = append(changes, &github.TreeEntry{Path: github.Ptr(f.Path), Mode: github.Ptr("100644"), Type: github.Ptr("blob"), Content: github.Ptr(string(f.Content))})
	}
	tree, _, err := client.Git.CreateTree(ctx, c.Owner, repo, treeSHA, changes)
	if err != nil {
		return Receipt{}, fmt.Errorf("create export tree: %w", err)
	}
	commitMessage := fmt.Sprintf("feat: export Sneat.app Space %s (%s)", s.SpaceID, s.SourceRevision)
	newCommit, _, err := client.Git.CreateCommit(ctx, c.Owner, repo, github.Commit{Message: github.Ptr(commitMessage), Tree: &github.Tree{SHA: github.Ptr(tree.GetSHA())}, Parents: []*github.Commit{{SHA: github.Ptr(base)}}}, nil)
	if err != nil {
		return Receipt{}, fmt.Errorf("create export commit: %w", err)
	}
	head := newCommit.GetSHA()
	if head == "" {
		return Receipt{}, errors.New("GitHub returned export commit without SHA")
	}
	current, _, err := client.Git.GetRef(ctx, c.Owner, repo, "heads/"+c.Branch)
	if err != nil || current.GetObject().GetSHA() != base {
		return Receipt{}, ErrExportConflict
	}
	branch := "ovdb/export/" + safeBranch(s.SpaceID, idempotencyKey)
	if _, _, err = client.Git.CreateRef(ctx, c.Owner, repo, github.CreateRef{Ref: "refs/heads/" + branch, SHA: head}); err != nil {
		return Receipt{}, fmt.Errorf("create export branch: %w", err)
	}
	body := fmt.Sprintf("OpenVaultDB one-time Space export.\n\nSpace: %s\nSource revision: %s\nSchema identity: %s\nManaged path: %s\nCorrelation: %s", s.SpaceID, s.SourceRevision, s.SchemaIdentity, prefix, idempotencyKey)
	pr, _, err := client.PullRequests.Create(ctx, c.Owner, repo, &github.NewPullRequest{Title: github.Ptr("feat: export Sneat.app Space " + s.SpaceID), Head: github.Ptr(branch), Base: github.Ptr(c.Branch), Body: github.Ptr(body)})
	if err != nil {
		if _, deleteErr := client.Git.DeleteRef(ctx, c.Owner, repo, "heads/"+branch); deleteErr != nil {
			return Receipt{}, fmt.Errorf("open export pull request: %w; cleanup export branch: %v", err, deleteErr)
		}
		return Receipt{}, fmt.Errorf("open export pull request: %w", err)
	}
	state, checkConclusion, checkedHead, checkErr := observeExportCheck(ctx, client, c.Owner, repo, head)
	if checkErr != nil {
		return Receipt{}, checkErr
	}
	return Receipt{RepositoryID: c.RepositoryID, InstallationID: c.InstallationID, Owner: c.Owner, Repository: c.Name, Branch: c.Branch, BaseHeadSHA: base, ExportBranch: branch, ExportHeadSHA: head, PRNumber: pr.GetNumber(), PRURL: pr.GetHTMLURL(), CheckedHeadSHA: checkedHead, CheckConclusion: checkConclusion, State: state}, nil
}

func (p *GitHubProvider) RefreshExport(ctx context.Context, r *Receipt) (Receipt, error) {
	if r == nil {
		return Receipt{}, ErrExportNotFound
	}
	if r.InstallationID <= 0 || r.Owner == "" || r.Repository == "" {
		return Receipt{}, errors.New("export receipt lacks repository identity")
	}
	token, err := p.Minter(ctx, r.InstallationID, r.Owner+"/"+r.Repository, map[string]string{"checks": "read", "contents": "read", "metadata": "read", "pull_requests": "read"})
	if err != nil {
		return Receipt{}, fmt.Errorf("mint export status token: %w", err)
	}
	options := []github.ClientOptionsFunc{github.WithHTTPClient(p.Client), github.WithAuthToken(token)}
	if p.APIBaseURL != "https://api.github.com" {
		base := p.APIBaseURL + "/"
		options = append(options, github.WithURLs(&base, &base))
	}
	client, err := github.NewClient(options...)
	if err != nil {
		return Receipt{}, err
	}
	inspected, _, err := client.Repositories.Get(ctx, r.Owner, r.Repository)
	if err != nil || !inspected.GetPrivate() || (r.RepositoryID > 0 && inspected.GetID() != r.RepositoryID) {
		return *r, fmt.Errorf("%w: repository identity or visibility changed", ErrExportDisconnected)
	}
	pr, _, err := client.PullRequests.Get(ctx, r.Owner, r.Repository, r.PRNumber)
	if err != nil {
		return Receipt{}, fmt.Errorf("read export pull request: %w", err)
	}
	expectedHead := r.ExportHeadSHA
	observedHead := pr.GetHead().GetSHA()
	if expectedHead != "" && observedHead != expectedHead {
		return *r, fmt.Errorf("%w: export pull request head changed", ErrExportConflict)
	}
	r.ExportHeadSHA = observedHead
	r.MergeCommitSHA = pr.GetMergeCommitSHA()
	defaultRef, _, err := client.Git.GetRef(ctx, r.Owner, r.Repository, "heads/"+r.Branch)
	if err != nil {
		return *r, fmt.Errorf("read export default branch head: %w", err)
	}
	defaultHead := defaultRef.GetObject().GetSHA()
	if pr.GetMerged() {
		if r.MergeCommitSHA == "" {
			return *r, fmt.Errorf("%w: merged pull request has no merge commit", ErrExportConflict)
		}
		comparison, _, err := client.Repositories.CompareCommits(ctx, r.Owner, r.Repository, defaultHead, r.MergeCommitSHA, nil)
		if err != nil || (comparison.GetStatus() != "behind" && comparison.GetStatus() != "identical") {
			return *r, fmt.Errorf("%w: merge commit is not on current default branch", ErrExportConflict)
		}
		r.State = StateMerged
		return *r, nil
	}
	if pr.GetState() == "closed" {
		r.State = StateClosedUnmerged
		return *r, nil
	}
	if r.BaseHeadSHA != "" && defaultHead != r.BaseHeadSHA {
		return *r, fmt.Errorf("%w: default branch advanced", ErrExportConflict)
	}
	state, conclusion, checked, checkErr := observeExportCheck(ctx, client, r.Owner, r.Repository, r.ExportHeadSHA)
	if checkErr != nil {
		return *r, fmt.Errorf("read export checks: %w", checkErr)
	}
	r.State, r.CheckConclusion, r.CheckedHeadSHA = state, conclusion, checked
	return *r, nil
}
func observeExportCheck(ctx context.Context, client *github.Client, owner, repo, head string) (State, connection4ovdb.CheckConclusion, string, error) {
	name := "Validate repository"
	appID := int64(15368)
	checks, _, err := client.Checks.ListCheckRunsForRef(ctx, owner, repo, head, &github.ListCheckRunsOptions{CheckName: github.Ptr(name), AppID: &appID})
	if err != nil {
		return StateCreating, "", "", err
	}
	if checks.GetTotal() == 0 {
		return StateCreating, "", "", nil
	}
	for _, run := range checks.CheckRuns {
		if run.GetHeadSHA() != head {
			continue
		}
		if run.GetStatus() != "completed" {
			return StateCreating, connection4ovdb.CheckActionRequired, head, nil
		}
		conclusion := connection4ovdb.CheckConclusion(run.GetConclusion())
		if conclusion != connection4ovdb.CheckSuccess {
			return StateChecksFailed, conclusion, head, nil
		}
		return StateReadyToMerge, conclusion, head, nil
	}
	return StateCreating, "", "", nil
}
func safeBranch(space, key string) string {
	digest := sha256.Sum256([]byte(space + "\x00" + key))
	suffix := hex.EncodeToString(digest[:])[:16]
	v := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, space)
	if len(v) > 40 {
		v = v[:40]
	}
	return v + "-" + suffix
}
