package onboarding4ovdb

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/go-github/v88/github"
	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
)

const ValidationCheckName = "Validate repository"

var ErrPullRequestHeadMoved = errors.New("onboarding pull-request head moved")

type StatusRequest struct {
	InstallationID       int64
	Owner                string
	Repository           string
	ExpectedRepositoryID int64
	DefaultBranch        string
	Branch               string
	PRNumber             int
	ExpectedPRHeadSHA    string
	InGitDBCLIVersion    string
}

type StatusResult struct {
	State              connection4ovdb.OnboardingState
	ProfilePreexisting bool
	DefaultHeadSHA     string
	PRNumber           int
	PRURL              string
	PRHeadSHA          string
	MergeCommitSHA     string
	CheckConclusion    connection4ovdb.CheckConclusion
	CheckedHeadSHA     string
}

func (p *GitHubProvider) RefreshOnboarding(ctx context.Context, request StatusRequest) (StatusResult, error) {
	if err := request.validate(); err != nil {
		return StatusResult{}, err
	}
	client, err := p.installationClient(ctx, request.InstallationID, request.Owner+"/"+request.Repository, token4ovdb.OnboardingStatusPermissions)
	if err != nil {
		return StatusResult{}, err
	}
	repository, err := inspectRepository(ctx, client, request.Owner, request.Repository)
	if err != nil {
		if errors.Is(err, ErrRepositoryMustBePrivate) {
			return StatusResult{}, fmt.Errorf("%w: %v", ErrRepositoryDisconnected, err)
		}
		return StatusResult{}, err
	}
	if repository.RepositoryID != request.ExpectedRepositoryID {
		return StatusResult{}, fmt.Errorf("%w: stable repository identity changed after onboarding", ErrRepositoryDisconnected)
	}
	if repository.DefaultBranch != request.DefaultBranch {
		return StatusResult{}, errors.New("repository default branch changed after onboarding")
	}

	result := StatusResult{State: connection4ovdb.OnboardingPending, DefaultHeadSHA: repository.BaseHeadSHA}
	pullRequest, err := findOnboardingPullRequest(ctx, client, request)
	if err != nil {
		return StatusResult{}, err
	}
	if pullRequest == nil {
		profile, profileErr := SneatProfile(request.DefaultBranch, ValidationActionSHA, request.InGitDBCLIVersion)
		if profileErr != nil {
			return StatusResult{}, profileErr
		}
		missing, missingErr := findMissingManagedFiles(ctx, client, request.Owner, request.Repository, repository.BaseHeadSHA, profile)
		if missingErr != nil {
			return StatusResult{}, missingErr
		}
		if len(missing) != 0 {
			return result, nil
		}
		result.ProfilePreexisting = true
		result.CheckedHeadSHA = repository.BaseHeadSHA
		result.CheckConclusion, result.State, err = observeValidationCheck(ctx, client, request.Owner, request.Repository, repository.BaseHeadSHA, true)
		if err != nil {
			return result, err
		}
		currentDefaultHead, headErr := readBranchHead(ctx, client, request.Owner, request.Repository, request.DefaultBranch)
		if headErr != nil {
			return StatusResult{}, headErr
		}
		if currentDefaultHead != repository.BaseHeadSHA {
			result.DefaultHeadSHA = currentDefaultHead
			result.CheckedHeadSHA = ""
			result.CheckConclusion = ""
			result.State = connection4ovdb.OnboardingValidating
		}
		return result, nil
	}
	if pullRequest.GetBase().GetRef() != request.DefaultBranch || pullRequest.GetHead().GetRef() != request.Branch {
		return StatusResult{}, errors.New("onboarding pull request targets an unexpected branch")
	}
	if pullRequest.GetBase().GetRepo().GetID() != request.ExpectedRepositoryID {
		return StatusResult{}, errors.New("onboarding pull request targets an unexpected repository")
	}
	headSHA := pullRequest.GetHead().GetSHA()
	if headSHA == "" {
		return StatusResult{}, errors.New("GitHub returned an onboarding pull request without a head SHA")
	}
	if request.ExpectedPRHeadSHA != "" && headSHA != request.ExpectedPRHeadSHA {
		return StatusResult{}, ErrPullRequestHeadMoved
	}
	if err := verifyOnboardingPullRequestFiles(ctx, client, request, pullRequest.GetNumber(), headSHA); err != nil {
		return StatusResult{}, err
	}
	result.PRNumber = pullRequest.GetNumber()
	result.PRURL = pullRequest.GetHTMLURL()
	result.PRHeadSHA = headSHA

	if pullRequest.GetMerged() {
		result.MergeCommitSHA = pullRequest.GetMergeCommitSHA()
		if result.MergeCommitSHA == "" {
			return StatusResult{}, errors.New("merged onboarding pull request has no merge commit SHA")
		}
		if err := verifyManagedProfile(ctx, client, request, repository.BaseHeadSHA); err != nil {
			return StatusResult{}, fmt.Errorf("verify merged onboarding profile: %w", err)
		}
		result.CheckedHeadSHA = repository.BaseHeadSHA
		result.CheckConclusion, result.State, err = observeValidationCheck(ctx, client, request.Owner, request.Repository, repository.BaseHeadSHA, true)
		if err != nil {
			return result, err
		}
		currentDefaultHead, headErr := readBranchHead(ctx, client, request.Owner, request.Repository, request.DefaultBranch)
		if headErr != nil {
			return StatusResult{}, headErr
		}
		if currentDefaultHead != repository.BaseHeadSHA {
			result.DefaultHeadSHA = currentDefaultHead
			result.CheckedHeadSHA = ""
			result.CheckConclusion = ""
			result.State = connection4ovdb.OnboardingValidating
		}
		return result, err
	}
	if pullRequest.GetState() == "closed" {
		result.State = connection4ovdb.OnboardingClosedUnmerged
		return result, nil
	}
	result.CheckedHeadSHA = headSHA
	result.CheckConclusion, result.State, err = observeValidationCheck(ctx, client, request.Owner, request.Repository, headSHA, false)
	if err != nil {
		return result, err
	}
	currentPullRequest, _, getErr := client.PullRequests.Get(ctx, request.Owner, request.Repository, pullRequest.GetNumber())
	if getErr != nil {
		return StatusResult{}, fmt.Errorf("re-read onboarding pull request: %w", getErr)
	}
	if currentPullRequest.GetHead().GetSHA() != headSHA {
		return StatusResult{}, ErrPullRequestHeadMoved
	}
	return result, err
}

func readBranchHead(ctx context.Context, client *github.Client, owner, repository, branch string) (string, error) {
	ref, _, err := client.Git.GetRef(ctx, owner, repository, "heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("re-read repository default branch head: %w", err)
	}
	headSHA := ref.GetObject().GetSHA()
	if headSHA == "" {
		return "", ErrRepositoryIsEmpty
	}
	return headSHA, nil
}

func (r StatusRequest) validate() error {
	if r.InstallationID <= 0 || r.ExpectedRepositoryID <= 0 {
		return errors.New("installation and repository ids must be positive")
	}
	if strings.TrimSpace(r.Owner) == "" || strings.Contains(r.Owner, "/") || strings.TrimSpace(r.Repository) == "" || strings.Contains(r.Repository, "/") {
		return errors.New("repository owner and name are invalid")
	}
	if strings.TrimSpace(r.DefaultBranch) == "" || strings.TrimSpace(r.Branch) == "" {
		return errors.New("default and onboarding branches are required")
	}
	if r.PRNumber < 0 {
		return errors.New("pull-request number cannot be negative")
	}
	if !cliVersion.MatchString(r.InGitDBCLIVersion) {
		return errors.New("a pinned InGitDB CLI version is required")
	}
	return nil
}

func findOnboardingPullRequest(ctx context.Context, client *github.Client, request StatusRequest) (*github.PullRequest, error) {
	if request.PRNumber > 0 {
		pullRequest, _, err := client.PullRequests.Get(ctx, request.Owner, request.Repository, request.PRNumber)
		if err != nil {
			return nil, fmt.Errorf("read onboarding pull request: %w", err)
		}
		return pullRequest, nil
	}
	pullRequests, _, err := client.PullRequests.List(ctx, request.Owner, request.Repository, &github.PullRequestListOptions{
		State: "all", Head: request.Owner + ":" + request.Branch, Base: request.DefaultBranch,
		ListOptions: github.ListOptions{PerPage: 10},
	})
	if err != nil {
		return nil, fmt.Errorf("find onboarding pull request: %w", err)
	}
	if len(pullRequests) == 0 {
		return nil, nil
	}
	if len(pullRequests) != 1 {
		return nil, errors.New("multiple pull requests use the deterministic onboarding branch")
	}
	return pullRequests[0], nil
}

func verifyOnboardingPullRequestFiles(ctx context.Context, client *github.Client, request StatusRequest, pullRequestNumber int, headSHA string) error {
	if err := verifyManagedProfile(ctx, client, request, headSHA); err != nil {
		return err
	}
	profile, err := SneatProfile(request.DefaultBranch, ValidationActionSHA, request.InGitDBCLIVersion)
	if err != nil {
		return err
	}
	managedPaths := make(map[string]struct{}, len(profile))
	for _, file := range profile {
		managedPaths[file.Path] = struct{}{}
	}
	page := 1
	changedCount := 0
	for {
		files, response, listErr := client.PullRequests.ListFiles(ctx, request.Owner, request.Repository, pullRequestNumber, &github.ListOptions{Page: page, PerPage: 100})
		if listErr != nil {
			return fmt.Errorf("list onboarding pull-request files: %w", listErr)
		}
		for _, file := range files {
			changedCount++
			if _, ok := managedPaths[file.GetFilename()]; !ok {
				return fmt.Errorf("onboarding pull request changes unexpected path %q", file.GetFilename())
			}
		}
		if response == nil || response.NextPage == 0 {
			break
		}
		page = response.NextPage
	}
	if changedCount == 0 {
		return errors.New("onboarding pull request has no managed file changes")
	}
	return nil
}

func verifyManagedProfile(ctx context.Context, client *github.Client, request StatusRequest, ref string) error {
	profile, err := SneatProfile(request.DefaultBranch, ValidationActionSHA, request.InGitDBCLIVersion)
	if err != nil {
		return err
	}
	missing, err := findMissingManagedFiles(ctx, client, request.Owner, request.Repository, ref, profile)
	if err != nil {
		return err
	}
	if len(missing) != 0 {
		return errors.New("onboarding profile is incomplete at the observed head")
	}
	return nil
}

func observeValidationCheck(ctx context.Context, client *github.Client, owner, repository, headSHA string, merged bool) (connection4ovdb.CheckConclusion, connection4ovdb.OnboardingState, error) {
	checkName := ValidationCheckName
	filter := "latest"
	appID := GitHubActionsAppID
	results, _, err := client.Checks.ListCheckRunsForRef(ctx, owner, repository, headSHA, &github.ListCheckRunsOptions{
		CheckName: &checkName, Filter: &filter, AppID: &appID, ListOptions: github.ListOptions{PerPage: 100},
	})
	if err != nil {
		return "", connection4ovdb.OnboardingValidating, fmt.Errorf("read validation check for exact head %s: %w", headSHA, err)
	}
	if results == nil || len(results.CheckRuns) == 0 || results.CheckRuns[0].GetStatus() != "completed" {
		return "", connection4ovdb.OnboardingValidating, nil
	}
	conclusion := connection4ovdb.CheckConclusion(results.CheckRuns[0].GetConclusion())
	if conclusion != connection4ovdb.CheckSuccess {
		return conclusion, connection4ovdb.OnboardingChecksFailed, nil
	}
	if merged {
		return conclusion, connection4ovdb.OnboardingReady, nil
	}
	return conclusion, connection4ovdb.OnboardingReadyToMerge, nil
}
