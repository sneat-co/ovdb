package save4ovdb

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
	"github.com/sneat-co/ovdb/backend/internal/githubapi"
)

// TokenProvider supplies a short-lived GitHub access token. It matches
// token4ovdb.TokenProvider so a Minter's Provider can be injected directly
// without pulling Firestore/DAL packages into save4ovdb.
type TokenProvider interface {
	Token(ctx context.Context) (token string, err error)
}

// MaxFilesPerCommit is the maximum total number of upserted and deleted files
// accepted in a single Commit call.
const MaxFilesPerCommit = 500

const defaultRateLimitWait = time.Minute

var (
	ErrNotPrivate   = errors.New("repository is not private")
	ErrArchived     = errors.New("repository is archived")
	ErrOwnerChanged = errors.New("repository owner changed")
	ErrNoAccess     = errors.New("no access to repository")
	ErrProtected    = errors.New("branch is protected")
	ErrHeadMoved    = errors.New("branch head moved")
	ErrTooManyFiles = errors.New("commit exceeds maximum file limit")
	ErrRateLimited  = errors.New("github rate limit exceeded")
)

// RateLimitError reports a GitHub primary or secondary rate limit and how long
// the caller should wait before retrying.
type RateLimitError struct {
	WaitAfter time.Duration
	Secondary bool
}

func (e *RateLimitError) Error() string {
	if e.Secondary {
		return fmt.Sprintf("github secondary rate limit exceeded: wait %s", e.WaitAfter)
	}
	return fmt.Sprintf("github rate limit exceeded: wait %s", e.WaitAfter)
}

func (e *RateLimitError) Unwrap() error { return ErrRateLimited }

func (e *RateLimitError) Is(target error) bool {
	_, ok := target.(*RateLimitError)
	return ok
}

// RepoHead is the observed state of a repository's default branch.
type RepoHead struct {
	RepositoryID  int64
	OwnerID       int64
	Owner         string
	Repo          string
	DefaultBranch string
	CommitSHA     string
	TreeSHA       string
	Empty         bool
	// Paths maps blob path -> blob SHA from the recursive tree listing.
	// When TreeTruncated is true, Paths is incomplete.
	Paths         map[string]string
	TreeTruncated bool
}

// Committer writes one commit at a time onto an exact head of a single private
// GitHub repository identified by its numeric repository ID.
type Committer struct {
	repoID          int64
	expectedOwnerID int64
	tokens          TokenProvider
	httpClient      *http.Client
	apiBaseURL      string
	now             func() time.Time
}

// CommitterOption configures a Committer.
type CommitterOption func(*Committer)

// WithAPIBaseURL overrides the GitHub REST API base URL (for tests).
func WithAPIBaseURL(baseURL string) CommitterOption {
	return func(c *Committer) {
		c.apiBaseURL = strings.TrimRight(baseURL, "/")
	}
}

// WithNow overrides the clock used for rate-limit wait calculations.
func WithNow(now func() time.Time) CommitterOption {
	return func(c *Committer) {
		c.now = now
	}
}

// NewCommitter constructs a Committer for one repository identified by repoID
// whose owner must match expectedOwnerID.
func NewCommitter(repoID, expectedOwnerID int64, tokens TokenProvider, httpClient *http.Client, opts ...CommitterOption) (*Committer, error) {
	if repoID <= 0 {
		return nil, errors.New("repository ID must be positive")
	}
	if expectedOwnerID <= 0 {
		return nil, errors.New("expected owner ID must be positive")
	}
	if tokens == nil {
		return nil, errors.New("token provider is required")
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	c := &Committer{
		repoID:          repoID,
		expectedOwnerID: expectedOwnerID,
		tokens:          tokens,
		httpClient:      httpClient,
		apiBaseURL:      githubapi.DefaultBaseURL,
		now:             time.Now,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// Head reads the repository metadata and the default branch head commit and
// tree, or reports Empty=true if the repository has no commits yet.
func (c *Committer) Head(ctx context.Context) (RepoHead, error) {
	client, err := c.client(ctx)
	if err != nil {
		return RepoHead{}, err
	}
	info, err := c.inspectRepo(ctx, client)
	if err != nil {
		return RepoHead{}, err
	}
	head := RepoHead{
		RepositoryID:  info.id,
		OwnerID:       info.ownerID,
		Owner:         info.owner,
		Repo:          info.repo,
		DefaultBranch: info.defaultBranch,
	}
	ref, _, err := client.Git.GetRef(ctx, info.owner, info.repo, "heads/"+info.defaultBranch)
	if err != nil {
		if isEmptyRepoError(err) {
			head.Empty = true
			return head, nil
		}
		return RepoHead{}, classifyGitHubError(err, c.now(), "read default branch head", false)
	}
	commitSHA := ref.GetObject().GetSHA()
	commit, _, err := client.Git.GetCommit(ctx, info.owner, info.repo, commitSHA)
	if err != nil {
		return RepoHead{}, classifyGitHubError(err, c.now(), "read head commit", false)
	}
	treeSHA := commit.GetTree().GetSHA()
	tree, _, err := client.Git.GetTree(ctx, info.owner, info.repo, treeSHA, true)
	if err != nil {
		return RepoHead{}, classifyGitHubError(err, c.now(), "read head tree", false)
	}
	paths := make(map[string]string, len(tree.Entries))
	for _, entry := range tree.Entries {
		if entry.GetType() == "blob" && entry.GetPath() != "" {
			paths[entry.GetPath()] = entry.GetSHA()
		}
	}
	head.CommitSHA = commitSHA
	head.TreeSHA = treeSHA
	head.Paths = paths
	head.TreeTruncated = tree.GetTruncated()
	return head, nil
}

// Commit applies upserts and deletePaths onto exact head without force-pushing
// and without retrying if the branch moved. It returns changed=false when the
// resulting tree matches the base tree.
func (c *Committer) Commit(ctx context.Context, head RepoHead, message string, upserts []File, deletePaths []string) (string, bool, error) {
	if len(upserts)+len(deletePaths) > MaxFilesPerCommit {
		return "", false, fmt.Errorf("%w: %d files exceeds limit %d", ErrTooManyFiles, len(upserts)+len(deletePaths), MaxFilesPerCommit)
	}
	if strings.TrimSpace(message) == "" {
		return "", false, errors.New("commit message is required")
	}
	orderedUpserts, upsertSet, err := normalizeUpserts(upserts)
	if err != nil {
		return "", false, err
	}
	orderedDeletes, err := normalizeDeletes(deletePaths, upsertSet)
	if err != nil {
		return "", false, err
	}

	client, err := c.client(ctx)
	if err != nil {
		return "", false, err
	}
	// Re-check repository privacy, archive status, owner, and current name before any write.
	info, err := c.inspectRepo(ctx, client)
	if err != nil {
		return "", false, err
	}
	branch := head.DefaultBranch
	if branch == "" {
		branch = info.defaultBranch
	}

	if head.Empty {
		if len(orderedUpserts) == 0 {
			return "", false, nil
		}
		first := orderedUpserts[0]
		resp, _, err := client.Repositories.CreateFile(ctx, info.owner, info.repo, first.Path, &github.RepositoryContentFileOptions{
			Message: github.Ptr(message),
			Content: first.Content,
			Branch:  github.Ptr(branch),
		})
		if err != nil {
			return "", false, classifyGitHubError(err, c.now(), "create initial file", true)
		}
		initCommitSHA := resp.GetSHA()
		if len(orderedUpserts) == 1 {
			return initCommitSHA, true, nil
		}
		initTreeSHA := resp.Commit.GetTree().GetSHA()
		if initTreeSHA == "" {
			initCommit, _, err := client.Git.GetCommit(ctx, info.owner, info.repo, initCommitSHA)
			if err != nil {
				return "", false, classifyGitHubError(err, c.now(), "read initial commit", false)
			}
			initTreeSHA = initCommit.GetTree().GetSHA()
		}
		return c.commitOnBase(ctx, client, info, branch, initCommitSHA, initTreeSHA, nil, false, message, orderedUpserts[1:], nil)
	}

	return c.commitOnBase(ctx, client, info, branch, head.CommitSHA, head.TreeSHA, head.Paths, head.TreeTruncated, message, orderedUpserts, orderedDeletes)
}

func (c *Committer) commitOnBase(
	ctx context.Context,
	client *github.Client,
	info repoInfo,
	branch, baseCommitSHA, baseTreeSHA string,
	basePaths map[string]string,
	treeTruncated bool,
	message string,
	upserts []File,
	deletePaths []string,
) (string, bool, error) {
	checker := &treePathChecker{
		client:        client,
		owner:         info.owner,
		repo:          info.repo,
		commitSHA:     baseCommitSHA,
		rootTreeSHA:   baseTreeSHA,
		knownPaths:    basePaths,
		treeTruncated: treeTruncated,
		now:           c.now,
		cache:         make(map[string]*github.Tree),
	}
	var effectiveDeletes []string
	for _, p := range deletePaths {
		exists, err := checker.exists(ctx, p)
		if err != nil {
			return "", false, err
		}
		if exists {
			effectiveDeletes = append(effectiveDeletes, p)
		}
	}
	if len(upserts) == 0 && len(effectiveDeletes) == 0 {
		return "", false, nil
	}

	entries := make([]*github.TreeEntry, 0, len(upserts)+len(effectiveDeletes))
	for _, f := range upserts {
		// Compare against base tree using the local Git blob SHA-1 so unchanged
		// files are omitted and no per-file CreateBlob requests are needed.
		if basePaths[f.Path] == gitBlobSHA(f.Content) {
			continue
		}
		entries = append(entries, &github.TreeEntry{
			Path:    github.Ptr(f.Path),
			Mode:    github.Ptr("100644"),
			Type:    github.Ptr("blob"),
			Content: github.Ptr(string(f.Content)),
		})
	}
	for _, p := range effectiveDeletes {
		entries = append(entries, &github.TreeEntry{Path: github.Ptr(p)})
	}
	if len(entries) == 0 {
		return "", false, nil
	}

	newTree, _, err := client.Git.CreateTree(ctx, info.owner, info.repo, baseTreeSHA, entries)
	if err != nil {
		return "", false, classifyGitHubError(err, c.now(), "create tree", false)
	}
	if newTree.GetSHA() == baseTreeSHA {
		return "", false, nil
	}

	newCommit, _, err := client.Git.CreateCommit(ctx, info.owner, info.repo, github.Commit{
		Message: github.Ptr(message),
		Tree:    &github.Tree{SHA: newTree.SHA},
		Parents: []*github.Commit{{SHA: github.Ptr(baseCommitSHA)}},
	}, nil)
	if err != nil {
		return "", false, classifyGitHubError(err, c.now(), "create commit", false)
	}
	newCommitSHA := newCommit.GetSHA()

	if _, _, err := client.Git.UpdateRef(ctx, info.owner, info.repo, "heads/"+branch, github.UpdateRef{
		SHA:   newCommitSHA,
		Force: github.Ptr(false),
	}); err != nil {
		return "", false, classifyGitHubError(err, c.now(), "update branch ref", true)
	}
	return newCommitSHA, true, nil
}

// gitBlobSHA computes Git's blob object ID: SHA-1("blob <len>\0<content>").
func gitBlobSHA(content []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

type repoInfo struct {
	id            int64
	ownerID       int64
	owner         string
	repo          string
	defaultBranch string
}

func (c *Committer) client(ctx context.Context) (*github.Client, error) {
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("obtain github token: %w", err)
	}
	if strings.TrimSpace(token) == "" {
		return nil, ErrNoAccess
	}
	return githubapi.NewClient(c.httpClient, token, c.apiBaseURL)
}

func (c *Committer) inspectRepo(ctx context.Context, client *github.Client) (repoInfo, error) {
	repo, _, err := client.Repositories.GetByID(ctx, c.repoID)
	if err != nil {
		return repoInfo{}, classifyGitHubError(err, c.now(), "get repository", false)
	}
	if !repo.GetPrivate() {
		return repoInfo{}, ErrNotPrivate
	}
	if repo.GetArchived() {
		return repoInfo{}, ErrArchived
	}
	if repo.GetOwner().GetID() != c.expectedOwnerID {
		return repoInfo{}, ErrOwnerChanged
	}
	info := repoInfo{
		id:            repo.GetID(),
		ownerID:       repo.GetOwner().GetID(),
		owner:         repo.GetOwner().GetLogin(),
		repo:          repo.GetName(),
		defaultBranch: repo.GetDefaultBranch(),
	}
	if info.owner == "" || info.repo == "" || info.defaultBranch == "" {
		return repoInfo{}, errors.New("github returned incomplete repository metadata")
	}
	return info, nil
}

type treePathChecker struct {
	client        *github.Client
	owner         string
	repo          string
	commitSHA     string
	rootTreeSHA   string
	knownPaths    map[string]string
	treeTruncated bool
	now           func() time.Time
	cache         map[string]*github.Tree
}

func (tc *treePathChecker) exists(ctx context.Context, path string) (bool, error) {
	if tc.knownPaths[path] != "" {
		return true, nil
	}
	if !tc.treeTruncated {
		return false, nil
	}
	segments := strings.Split(path, "/")
	currentTreeSHA := tc.rootTreeSHA
	for i := 0; ; i++ {
		seg := segments[i]
		tree, err := tc.getNonRecursiveTree(ctx, currentTreeSHA)
		if err != nil {
			return false, err
		}
		var matched *github.TreeEntry
		for _, entry := range tree.Entries {
			if entry.GetPath() == seg {
				matched = entry
				break
			}
		}
		if matched == nil {
			if tree.GetTruncated() {
				return tc.existsViaContents(ctx, path)
			}
			return false, nil
		}
		if i == len(segments)-1 {
			return matched.GetType() == "blob", nil
		}
		if matched.GetType() != "tree" {
			return false, nil
		}
		currentTreeSHA = matched.GetSHA()
	}
}

func (tc *treePathChecker) getNonRecursiveTree(ctx context.Context, sha string) (*github.Tree, error) {
	if cached, ok := tc.cache[sha]; ok {
		return cached, nil
	}
	tree, _, err := tc.client.Git.GetTree(ctx, tc.owner, tc.repo, sha, false)
	if err != nil {
		return nil, classifyGitHubError(err, tc.now(), "read subtree", false)
	}
	tc.cache[sha] = tree
	return tree, nil
}

func (tc *treePathChecker) existsViaContents(ctx context.Context, path string) (bool, error) {
	fileContent, _, _, err := tc.client.Repositories.GetContents(ctx, tc.owner, tc.repo, path, &github.RepositoryContentGetOptions{Ref: tc.commitSHA})
	if err != nil {
		if resp, _ := extractGitHubResponse(err); resp != nil && resp.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, classifyGitHubError(err, tc.now(), "check path existence", false)
	}
	return fileContent != nil, nil
}

func normalizeUpserts(upserts []File) ([]File, map[string]struct{}, error) {
	byPath := make(map[string]File, len(upserts))
	for _, f := range upserts {
		if err := validateRepoPath(f.Path); err != nil {
			return nil, nil, err
		}
		byPath[f.Path] = f
	}
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	ordered := make([]File, len(paths))
	set := make(map[string]struct{}, len(paths))
	for i, p := range paths {
		ordered[i] = byPath[p]
		set[p] = struct{}{}
	}
	return ordered, set, nil
}

func normalizeDeletes(deletePaths []string, upserts map[string]struct{}) ([]string, error) {
	seen := make(map[string]struct{}, len(deletePaths))
	var ordered []string
	for _, p := range deletePaths {
		if err := validateRepoPath(p); err != nil {
			return nil, err
		}
		if _, replaced := upserts[p]; replaced {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		ordered = append(ordered, p)
	}
	sort.Strings(ordered)
	return ordered, nil
}

func validateRepoPath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "//") || strings.Contains(p, `\`) {
		return fmt.Errorf("invalid repository path: %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("invalid repository path: %q", p)
		}
	}
	return nil
}

func isEmptyRepoError(err error) bool {
	resp, msg := extractGitHubResponse(err)
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusConflict {
		return true
	}
	return resp.StatusCode == http.StatusNotFound && strings.Contains(strings.ToLower(msg), "repository is empty")
}

func extractGitHubResponse(err error) (*http.Response, string) {
	var rle *github.RateLimitError
	if errors.As(err, &rle) {
		return rle.Response, rle.Message
	}
	var arle *github.AbuseRateLimitError
	if errors.As(err, &arle) {
		return arle.Response, arle.Message
	}
	var ge *github.ErrorResponse
	if errors.As(err, &ge) {
		return ge.Response, ge.Message
	}
	return nil, ""
}

func classifyGitHubError(err error, now time.Time, op string, writeConflictIsHeadMoved bool) error {
	resp, msg := extractGitHubResponse(err)
	if resp == nil {
		return fmt.Errorf("github %s: %w", op, err)
	}
	lowerMsg := strings.ToLower(msg)

	if rl := detectRateLimit(err, resp, lowerMsg, now); rl != nil {
		return rl
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusNotFound:
		return fmt.Errorf("%w: %s (HTTP %d)", ErrNoAccess, op, resp.StatusCode)
	case http.StatusForbidden:
		if isBranchProtectionMessage(lowerMsg) {
			return fmt.Errorf("%w: %s", ErrProtected, op)
		}
		if strings.Contains(lowerMsg, "archived") {
			return fmt.Errorf("%w: %s", ErrArchived, op)
		}
		return fmt.Errorf("%w: %s (HTTP 403)", ErrNoAccess, op)
	case http.StatusConflict, http.StatusUnprocessableEntity:
		if isBranchProtectionMessage(lowerMsg) {
			return fmt.Errorf("%w: %s", ErrProtected, op)
		}
		if writeConflictIsHeadMoved {
			return fmt.Errorf("%w: %s", ErrHeadMoved, op)
		}
	}
	return fmt.Errorf("github %s failed: HTTP %d", op, resp.StatusCode)
}

func detectRateLimit(err error, resp *http.Response, lowerMsg string, now time.Time) *RateLimitError {
	status := resp.StatusCode
	if status != http.StatusTooManyRequests && status != http.StatusForbidden {
		return nil
	}
	var rle *github.RateLimitError
	isPrimaryTyped := errors.As(err, &rle)
	var arle *github.AbuseRateLimitError
	isSecondaryTyped := errors.As(err, &arle)

	retryAfterHeader := strings.TrimSpace(resp.Header.Get("Retry-After"))
	remainingZero := strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0"
	mentionsSecondary := strings.Contains(lowerMsg, "secondary rate limit") || strings.Contains(lowerMsg, "abuse detection")
	mentionsRateLimit := strings.Contains(lowerMsg, "rate limit")

	if status == http.StatusForbidden && !isPrimaryTyped && !isSecondaryTyped && retryAfterHeader == "" && !remainingZero && !mentionsRateLimit && !mentionsSecondary {
		return nil
	}

	secondary := isSecondaryTyped || mentionsSecondary || (retryAfterHeader != "" && !remainingZero) || (status == http.StatusTooManyRequests && !remainingZero)
	wait := parseRateLimitWait(resp, now)
	return &RateLimitError{WaitAfter: wait, Secondary: secondary}
}

func parseRateLimitWait(resp *http.Response, now time.Time) time.Duration {
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
		if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return max(time.Duration(secs)*time.Second, 0)
		}
		if t, err := http.ParseTime(raw); err == nil {
			return max(t.Sub(now), 0)
		}
	}
	if raw := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")); raw != "" {
		if unixSec, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return max(time.Unix(unixSec, 0).Sub(now), 0)
		}
	}
	return defaultRateLimitWait
}

func isBranchProtectionMessage(lowerMsg string) bool {
	for _, needle := range []string{
		"protected branch",
		"branch protection",
		"repository rule",
		"rule violations",
		"required status check",
		"changes must be made through a pull request",
	} {
		if strings.Contains(lowerMsg, needle) {
			return true
		}
	}
	return false
}
