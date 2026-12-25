package onboarding4ovdb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/google/go-github/v88/github"
	"github.com/sneat-co/ovdb/backend/internal/githubapi"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
)

var connectionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var (
	ErrRepositoryMustBePrivate = errors.New("repository must be private")
	ErrRepositoryIsEmpty       = errors.New("repository has no default-branch commit")
	ErrRepositoryDisconnected  = errors.New("repository identity or visibility changed")
	ErrDefaultBranchMoved      = errors.New("repository default branch moved during onboarding")
	ErrOnboardingBranchExists  = errors.New("onboarding branch already exists")
)

// ManagedPathConflictError reports a repository path that OpenVaultDB
// owns but whose existing bytes differ from the reviewed profile.
type ManagedPathConflictError struct{ Path string }

func (e *ManagedPathConflictError) Error() string {
	return fmt.Sprintf("managed onboarding path %q already exists with incompatible content", e.Path)
}

// InstallationTokenMinter supplies a one-operation GitHub App token. The
// concrete minter caches tokens in memory only and keys them by permissions.
type InstallationTokenMinter interface {
	InstallationTokenForPermissions(ctx context.Context, installationID int64, repo string, permissions token4ovdb.InstallationPermissions) (string, error)
}

// OpenRequest identifies one data-free onboarding attempt.
type OpenRequest struct {
	ConnectionID         string
	Branch               string
	InstallationID       int64
	Owner                string
	Repository           string
	InGitDBCLIVersion    string
	ExpectedRepositoryID int64
	ExpectedBaseHeadSHA  string
}

// OpenResult is the provider receipt persisted by the control plane. It
// contains no token and no Space record data.
type OpenResult struct {
	RepositoryID  int64
	Owner         string
	Repository    string
	DefaultBranch string
	BaseHeadSHA   string
	Branch        string
	HeadSHA       string
	PRNumber      int
	PRURL         string
	AlreadyExists bool
}

// RepositoryReceipt is the immutable identity and exact default head observed
// before a control-plane connection is persisted.
type RepositoryReceipt struct {
	RepositoryID  int64
	Owner         string
	Repository    string
	DefaultBranch string
	BaseHeadSHA   string
}

// GitHubProvider publishes the reviewed profile through GitHub's REST Git-data
// and pull-request APIs. It never clones a repository.
type GitHubProvider struct {
	minter     InstallationTokenMinter
	httpClient *http.Client
	apiBaseURL string
}

func NewGitHubProvider(minter InstallationTokenMinter, httpClient *http.Client, apiBaseURL string) (*GitHubProvider, error) {
	if minter == nil {
		return nil, errors.New("installation token minter is required")
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if strings.TrimSpace(apiBaseURL) == "" {
		apiBaseURL = token4ovdb.DefaultGitHubAPIBaseURL
	}
	return &GitHubProvider{minter: minter, httpClient: httpClient, apiBaseURL: strings.TrimRight(apiBaseURL, "/")}, nil
}

func (p *GitHubProvider) InspectRepository(ctx context.Context, installationID int64, owner, repository string) (RepositoryReceipt, error) {
	if installationID <= 0 || strings.TrimSpace(owner) == "" || strings.TrimSpace(repository) == "" || strings.Contains(owner, "/") || strings.Contains(repository, "/") {
		return RepositoryReceipt{}, errors.New("valid installation, owner, and repository are required")
	}
	client, err := p.installationClient(ctx, installationID, owner+"/"+repository, token4ovdb.RepositoryInspectionPermissions)
	if err != nil {
		return RepositoryReceipt{}, err
	}
	return inspectRepository(ctx, client, owner, repository)
}

func (p *GitHubProvider) OpenPullRequest(ctx context.Context, request OpenRequest) (OpenResult, error) {
	if err := request.validate(); err != nil {
		return OpenResult{}, err
	}
	client, err := p.installationClient(ctx, request.InstallationID, request.Owner+"/"+request.Repository, token4ovdb.OnboardingPermissions)
	if err != nil {
		return OpenResult{}, err
	}
	inspected, err := inspectRepository(ctx, client, request.Owner, request.Repository)
	if err != nil {
		return OpenResult{}, err
	}
	defaultBranch := inspected.DefaultBranch
	baseHead := inspected.BaseHeadSHA
	if request.ExpectedRepositoryID > 0 && inspected.RepositoryID != request.ExpectedRepositoryID {
		return OpenResult{}, errors.New("stable repository identity changed during onboarding")
	}
	if request.ExpectedBaseHeadSHA != "" && baseHead != request.ExpectedBaseHeadSHA {
		return OpenResult{}, ErrDefaultBranchMoved
	}

	profile, err := SneatProfile(defaultBranch, ValidationActionSHA, request.InGitDBCLIVersion)
	if err != nil {
		return OpenResult{}, err
	}
	missing, err := findMissingManagedFiles(ctx, client, request.Owner, request.Repository, baseHead, profile)
	if err != nil {
		return OpenResult{}, err
	}
	result := OpenResult{
		RepositoryID: inspected.RepositoryID, Owner: inspected.Owner, Repository: inspected.Repository,
		DefaultBranch: defaultBranch, BaseHeadSHA: baseHead, Branch: request.Branch,
	}
	if len(missing) == 0 {
		result.AlreadyExists = true
		return result, nil
	}

	branch := request.Branch
	if branchRef, _, refErr := client.Git.GetRef(ctx, request.Owner, request.Repository, "heads/"+branch); refErr == nil {
		return recoverOnboardingBranch(ctx, client, request, profile, result, branchRef)
	} else if githubStatus(refErr) != http.StatusNotFound {
		return OpenResult{}, fmt.Errorf("check onboarding branch: %w", refErr)
	}

	baseCommit, _, err := client.Git.GetCommit(ctx, request.Owner, request.Repository, baseHead)
	if err != nil {
		return OpenResult{}, fmt.Errorf("read base commit: %w", err)
	}
	baseTreeSHA := baseCommit.GetTree().GetSHA()
	if baseTreeSHA == "" {
		return OpenResult{}, errors.New("GitHub base commit has no tree")
	}
	entries := make([]*github.TreeEntry, 0, len(missing))
	for _, file := range missing {
		entries = append(entries, &github.TreeEntry{Path: github.Ptr(file.Path), Mode: github.Ptr("100644"), Type: github.Ptr("blob"), Content: github.Ptr(file.Content)})
	}
	tree, _, err := client.Git.CreateTree(ctx, request.Owner, request.Repository, baseTreeSHA, entries)
	if err != nil {
		return OpenResult{}, fmt.Errorf("create onboarding tree: %w", err)
	}
	commit, _, err := client.Git.CreateCommit(ctx, request.Owner, request.Repository, github.Commit{
		Message: github.Ptr("chore: onboard OpenVaultDB repository validation"),
		Tree:    &github.Tree{SHA: tree.SHA},
		Parents: []*github.Commit{{SHA: github.Ptr(baseHead)}},
	}, nil)
	if err != nil {
		return OpenResult{}, fmt.Errorf("create onboarding commit: %w", err)
	}
	headSHA := commit.GetSHA()
	if headSHA == "" {
		return OpenResult{}, errors.New("GitHub returned an onboarding commit without SHA")
	}

	currentRef, _, err := client.Git.GetRef(ctx, request.Owner, request.Repository, "heads/"+defaultBranch)
	if err != nil {
		return OpenResult{}, fmt.Errorf("re-read default branch head: %w", err)
	}
	if currentRef.GetObject().GetSHA() != baseHead {
		return OpenResult{}, ErrDefaultBranchMoved
	}
	if _, _, err = client.Git.CreateRef(ctx, request.Owner, request.Repository, github.CreateRef{Ref: "refs/heads/" + branch, SHA: headSHA}); err != nil {
		return OpenResult{}, fmt.Errorf("create onboarding branch: %w", err)
	}
	pullRequest, err := createOnboardingPullRequest(ctx, client, request.Owner, request.Repository, branch, defaultBranch)
	if err != nil {
		if _, deleteErr := client.Git.DeleteRef(ctx, request.Owner, request.Repository, "heads/"+branch); deleteErr != nil {
			return OpenResult{}, fmt.Errorf("open onboarding pull request: %w; cleanup onboarding branch: %v", err, deleteErr)
		}
		return OpenResult{}, fmt.Errorf("open onboarding pull request: %w", err)
	}
	result.HeadSHA = headSHA
	result.PRNumber = pullRequest.GetNumber()
	result.PRURL = pullRequest.GetHTMLURL()
	return result, nil
}

func recoverOnboardingBranch(ctx context.Context, client *github.Client, request OpenRequest, profile []ManagedFile, result OpenResult, branchRef *github.Reference) (OpenResult, error) {
	headSHA := branchRef.GetObject().GetSHA()
	if headSHA == "" {
		return OpenResult{}, ErrOnboardingBranchExists
	}
	missing, err := findMissingManagedFiles(ctx, client, request.Owner, request.Repository, headSHA, profile)
	if err != nil || len(missing) != 0 {
		return OpenResult{}, ErrOnboardingBranchExists
	}
	existing, err := findBranchPullRequest(ctx, client, request.Owner, request.Repository, request.Branch, result.DefaultBranch)
	if err != nil {
		return OpenResult{}, err
	}
	if existing != nil {
		if existing.GetHead().GetRef() != request.Branch || existing.GetHead().GetSHA() != headSHA || existing.GetBase().GetRef() != result.DefaultBranch {
			return OpenResult{}, ErrOnboardingBranchExists
		}
		result.HeadSHA = headSHA
		result.PRNumber = existing.GetNumber()
		result.PRURL = existing.GetHTMLURL()
		return result, nil
	}
	commit, response, err := client.Repositories.GetCommit(ctx, request.Owner, request.Repository, headSHA, &github.ListOptions{PerPage: 100})
	if err != nil {
		return OpenResult{}, fmt.Errorf("inspect recoverable onboarding commit: %w", err)
	}
	parents := commit.Parents
	if len(parents) != 1 || parents[0].GetSHA() != result.BaseHeadSHA || response == nil || response.NextPage != 0 {
		return OpenResult{}, ErrOnboardingBranchExists
	}
	if _, unexpected := unmanagedFile(commit.Files, profile); unexpected || len(commit.Files) == 0 {
		return OpenResult{}, ErrOnboardingBranchExists
	}
	pullRequest, err := createOnboardingPullRequest(ctx, client, request.Owner, request.Repository, request.Branch, result.DefaultBranch)
	if err != nil {
		return OpenResult{}, fmt.Errorf("open pull request for recoverable onboarding branch: %w", err)
	}
	result.HeadSHA = headSHA
	result.PRNumber = pullRequest.GetNumber()
	result.PRURL = pullRequest.GetHTMLURL()
	return result, nil
}

// findBranchPullRequest returns the only pull request of the deterministic
// onboarding branch, or nil. As every listed one it says nothing about a merge.
func findBranchPullRequest(ctx context.Context, client *github.Client, owner, repository, branch, defaultBranch string) (*github.PullRequest, error) {
	pullRequests, _, err := client.PullRequests.List(ctx, owner, repository, &github.PullRequestListOptions{
		State: "all", Head: owner + ":" + branch, Base: defaultBranch,
		ListOptions: github.ListOptions{PerPage: 10},
	})
	if err != nil {
		return nil, fmt.Errorf("find onboarding pull request: %w", err)
	}
	switch len(pullRequests) {
	case 0:
		return nil, nil
	case 1:
		return pullRequests[0], nil
	default:
		return nil, errors.New("multiple pull requests use the deterministic onboarding branch")
	}
}

// unmanagedFile returns the first changed path that is not part of the profile.
func unmanagedFile(files []*github.CommitFile, profile []ManagedFile) (path string, found bool) {
	for _, file := range files {
		if !slices.ContainsFunc(profile, func(managed ManagedFile) bool { return managed.Path == file.GetFilename() }) {
			return file.GetFilename(), true
		}
	}
	return "", false
}

func createOnboardingPullRequest(ctx context.Context, client *github.Client, owner, repository, branch, defaultBranch string) (*github.PullRequest, error) {
	pullRequest, _, err := client.PullRequests.Create(ctx, owner, repository, &github.NewPullRequest{
		Title: github.Ptr("Onboard OpenVaultDB repository validation"),
		Head:  github.Ptr(branch),
		Base:  github.Ptr(defaultBranch),
		Body:  github.Ptr("Installs the data-free InGitDB repository profile and validation workflow for OpenVaultDB exports. This pull request contains no Sneat.app Space data."),
		Draft: github.Ptr(false),
	})
	return pullRequest, err
}

func (p *GitHubProvider) installationClient(ctx context.Context, installationID int64, fullName string, permissions token4ovdb.InstallationPermissions) (*github.Client, error) {
	token, err := p.minter.InstallationTokenForPermissions(ctx, installationID, fullName, permissions)
	if err != nil {
		return nil, fmt.Errorf("mint onboarding installation token: %w", err)
	}
	client, err := githubapi.NewClient(p.httpClient, token, p.apiBaseURL)
	if err != nil {
		return nil, fmt.Errorf("create GitHub client: %w", err)
	}
	return client, nil
}

func inspectRepository(ctx context.Context, client *github.Client, owner, repositoryName string) (RepositoryReceipt, error) {
	repository, _, err := client.Repositories.Get(ctx, owner, repositoryName)
	if err != nil {
		return RepositoryReceipt{}, fmt.Errorf("inspect repository: %w", err)
	}
	if !repository.GetPrivate() {
		return RepositoryReceipt{}, ErrRepositoryMustBePrivate
	}
	defaultBranch := repository.GetDefaultBranch()
	if repository.GetID() <= 0 || defaultBranch == "" {
		return RepositoryReceipt{}, errors.New("GitHub returned incomplete repository identity")
	}
	baseRef, _, err := client.Git.GetRef(ctx, owner, repositoryName, "heads/"+defaultBranch)
	if err != nil {
		if githubStatus(err) == http.StatusNotFound || githubStatus(err) == http.StatusConflict {
			return RepositoryReceipt{}, ErrRepositoryIsEmpty
		}
		return RepositoryReceipt{}, fmt.Errorf("read default branch head: %w", err)
	}
	baseHead := baseRef.GetObject().GetSHA()
	if baseHead == "" {
		return RepositoryReceipt{}, ErrRepositoryIsEmpty
	}
	return RepositoryReceipt{
		RepositoryID: repository.GetID(), Owner: repository.GetOwner().GetLogin(), Repository: repository.GetName(),
		DefaultBranch: defaultBranch, BaseHeadSHA: baseHead,
	}, nil
}

func (r OpenRequest) validate() error {
	expectedBranch, err := OnboardingBranch(r.ConnectionID)
	if err != nil {
		return err
	}
	if r.InstallationID <= 0 {
		return errors.New("installation id must be positive")
	}
	if r.Branch != expectedBranch {
		return errors.New("onboarding branch does not match the connection id")
	}
	if strings.TrimSpace(r.Owner) == "" || strings.Contains(r.Owner, "/") {
		return errors.New("repository owner is invalid")
	}
	if strings.TrimSpace(r.Repository) == "" || strings.Contains(r.Repository, "/") {
		return errors.New("repository name is invalid")
	}
	return nil
}

func OnboardingBranch(connectionID string) (string, error) {
	if !connectionIDPattern.MatchString(connectionID) {
		return "", errors.New("connection id must be 1-64 safe branch characters")
	}
	return "openvaultdb/onboard-" + strings.ToLower(connectionID), nil
}

func findMissingManagedFiles(ctx context.Context, client *github.Client, owner, repository, ref string, profile []ManagedFile) ([]ManagedFile, error) {
	missing := make([]ManagedFile, 0, len(profile))
	for _, expected := range profile {
		actual, directory, _, err := client.Repositories.GetContents(ctx, owner, repository, expected.Path, &github.RepositoryContentGetOptions{Ref: ref})
		if err != nil {
			if githubStatus(err) == http.StatusNotFound {
				missing = append(missing, expected)
				continue
			}
			return nil, fmt.Errorf("inspect managed path %q: %w", expected.Path, err)
		}
		if actual == nil || len(directory) != 0 || actual.GetType() != "file" {
			return nil, &ManagedPathConflictError{Path: expected.Path}
		}
		content, err := actual.GetContent()
		if err != nil {
			return nil, fmt.Errorf("decode managed path %q: %w", expected.Path, err)
		}
		if content != expected.Content {
			return nil, &ManagedPathConflictError{Path: expected.Path}
		}
	}
	return missing, nil
}

func githubStatus(err error) int {
	var response *github.ErrorResponse
	if errors.As(err, &response) && response.Response != nil {
		return response.Response.StatusCode
	}
	return 0
}
