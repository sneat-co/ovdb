package save4ovdb

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testSecretToken   = "ghs_SUPER_SECRET_TOKEN_DO_NOT_LEAK"
	testSecretContent = "TOP_SECRET_FILE_CONTENT_DO_NOT_LEAK"
)

type staticTokenProvider struct {
	token string
	err   error
}

func (s staticTokenProvider) Token(context.Context) (string, error) {
	return s.token, s.err
}

type fakeGitHub struct {
	repoID        int64
	ownerID       int64
	owner         string
	repo          string
	private       bool
	archived      bool
	defaultBranch string
	empty         bool
	headSHA       string
	treeSHA       string
	treeTruncated bool

	// trees maps treeSHA -> entries (both recursive and non-recursive views).
	recursiveEntries []map[string]any
	subtrees         map[string][]map[string]any
	subtreeTruncated map[string]bool
	contentsExists   map[string]bool

	// behaviors & assertions
	getByIDStatus       int
	getByIDBody         string
	getByIDHeaders      map[string]string
	getByIDEmptyMeta    bool
	getRefStatus        int
	getRefBody          string
	getCommitStatus     int
	getCommitBody       string
	getTreeStatus       int
	getTreeBody         string
	getSubtreeStatus    int
	getContentsStatus   int
	createTreeStatus    int
	createCommitStatus  int
	updateRefStatus     int
	updateRefBody       string
	updateRefHeaders    map[string]string
	createFileStatus    int
	createFileBody      string
	createFileNoTreeSHA bool
	createTreeSameSHA   bool
	requestCount        int
	writeCount          int
	createBlobCalls     int
	updateRefCalls      int
	createCommitCalls   int
	createFilePaths     []string
	lastUpdateForce     *bool
	lastCreateTreeBody  map[string]any
	lastCreateTreeBase  string
	renameAfterFirstGet string
	getByIDCalls        int
}

func newHealthyFakeGitHub() *fakeGitHub {
	return &fakeGitHub{
		repoID:        42,
		ownerID:       1001,
		owner:         "alice",
		repo:          "family-space",
		private:       true,
		defaultBranch: "main",
		headSHA:       "commit-1",
		treeSHA:       "tree-1",
		recursiveEntries: []map[string]any{
			{"path": "sneat/README.md", "mode": "100644", "type": "blob", "sha": "blob-readme"},
			{"path": "sneat/spaces/family1/old.yaml", "mode": "100644", "type": "blob", "sha": "blob-old"},
		},
		subtrees:         make(map[string][]map[string]any),
		subtreeTruncated: make(map[string]bool),
		contentsExists:   make(map[string]bool),
	}
}

func testGitBlobSHA(content []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func (f *fakeGitHub) client(t *testing.T) *http.Client {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testSecretToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		f.requestCount++
		if r.Method != http.MethodGet {
			f.writeCount++
		}
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path

		switch {
		case r.Method == http.MethodGet && path == fmt.Sprintf("/repositories/%d", f.repoID):
			f.getByIDCalls++
			if f.getByIDCalls > 1 && f.renameAfterFirstGet != "" {
				f.repo = f.renameAfterFirstGet
			}
			for k, v := range f.getByIDHeaders {
				w.Header().Set(k, v)
			}
			if f.getByIDStatus != 0 {
				w.WriteHeader(f.getByIDStatus)
				_, _ = w.Write([]byte(f.getByIDBody))
				return
			}
			if f.getByIDEmptyMeta {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":      f.repoID,
					"private": f.private,
					"owner":   map[string]any{"id": f.ownerID},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             f.repoID,
				"name":           f.repo,
				"full_name":      f.owner + "/" + f.repo,
				"private":        f.private,
				"archived":       f.archived,
				"default_branch": f.defaultBranch,
				"owner":          map[string]any{"id": f.ownerID, "login": f.owner},
			})

		case r.Method == http.MethodGet && path == fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", f.owner, f.repo, f.defaultBranch):
			if f.getRefStatus != 0 {
				w.WriteHeader(f.getRefStatus)
				_, _ = w.Write([]byte(f.getRefBody))
				return
			}
			if f.empty {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":"Git Repository is empty."}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ref":    "refs/heads/" + f.defaultBranch,
				"object": map[string]any{"sha": f.headSHA, "type": "commit"},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(path, fmt.Sprintf("/repos/%s/%s/git/commits/", f.owner, f.repo)):
			if f.getCommitStatus != 0 {
				w.WriteHeader(f.getCommitStatus)
				_, _ = w.Write([]byte(f.getCommitBody))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":  f.headSHA,
				"tree": map[string]any{"sha": f.treeSHA},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(path, fmt.Sprintf("/repos/%s/%s/git/trees/", f.owner, f.repo)):
			sha := strings.TrimPrefix(path, fmt.Sprintf("/repos/%s/%s/git/trees/", f.owner, f.repo))
			if r.URL.Query().Get("recursive") == "1" {
				if f.getTreeStatus != 0 {
					w.WriteHeader(f.getTreeStatus)
					_, _ = w.Write([]byte(f.getTreeBody))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sha":       sha,
					"truncated": f.treeTruncated,
					"tree":      f.recursiveEntries,
				})
				return
			}
			if f.getSubtreeStatus != 0 {
				w.WriteHeader(f.getSubtreeStatus)
				_, _ = w.Write([]byte(`{"message":"subtree error"}`))
				return
			}
			entries := f.subtrees[sha]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":       sha,
				"truncated": f.subtreeTruncated[sha],
				"tree":      entries,
			})

		case r.Method == http.MethodGet && strings.HasPrefix(path, fmt.Sprintf("/repos/%s/%s/contents/", f.owner, f.repo)):
			if f.getContentsStatus != 0 {
				w.WriteHeader(f.getContentsStatus)
				_, _ = w.Write([]byte(`{"message":"contents error"}`))
				return
			}
			filePath := strings.TrimPrefix(path, fmt.Sprintf("/repos/%s/%s/contents/", f.owner, f.repo))
			if !f.contentsExists[filePath] {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "file",
				"path": filePath,
				"sha":  "blob-from-contents",
			})

		case r.Method == http.MethodPut && strings.HasPrefix(path, fmt.Sprintf("/repos/%s/%s/contents/", f.owner, f.repo)):
			filePath := strings.TrimPrefix(path, fmt.Sprintf("/repos/%s/%s/contents/", f.owner, f.repo))
			f.createFilePaths = append(f.createFilePaths, filePath)
			if f.createFileStatus != 0 {
				w.WriteHeader(f.createFileStatus)
				_, _ = w.Write([]byte(f.createFileBody))
				return
			}
			f.empty = false
			f.headSHA = "commit-init"
			f.treeSHA = "tree-init"
			w.WriteHeader(http.StatusCreated)
			commitObj := map[string]any{"sha": "commit-init"}
			if !f.createFileNoTreeSHA {
				commitObj["tree"] = map[string]any{"sha": "tree-init"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": map[string]any{"path": filePath, "sha": "blob-init"},
				"commit":  commitObj,
			})

		case r.Method == http.MethodPost && path == fmt.Sprintf("/repos/%s/%s/git/blobs", f.owner, f.repo):
			f.createBlobCalls++
			t.Errorf("CreateBlob must not be called; put file content inline in CreateTree")
			w.WriteHeader(http.StatusInternalServerError)

		case r.Method == http.MethodPost && path == fmt.Sprintf("/repos/%s/%s/git/trees", f.owner, f.repo):
			if f.createTreeStatus != 0 {
				w.WriteHeader(f.createTreeStatus)
				_, _ = w.Write([]byte(`{"message":"tree error"}`))
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			f.lastCreateTreeBody = body
			f.lastCreateTreeBase, _ = body["base_tree"].(string)
			sha := "tree-new"
			if f.createTreeSameSHA {
				sha = f.lastCreateTreeBase
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": sha})

		case r.Method == http.MethodPost && path == fmt.Sprintf("/repos/%s/%s/git/commits", f.owner, f.repo):
			if f.createCommitStatus != 0 {
				w.WriteHeader(f.createCommitStatus)
				_, _ = w.Write([]byte(`{"message":"commit error"}`))
				return
			}
			f.createCommitCalls++
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": "commit-new"})

		case r.Method == http.MethodPatch && path == fmt.Sprintf("/repos/%s/%s/git/refs/heads/%s", f.owner, f.repo, f.defaultBranch):
			f.updateRefCalls++
			var body struct {
				SHA   string `json:"sha"`
				Force *bool  `json:"force"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.lastUpdateForce = body.Force
			for k, v := range f.updateRefHeaders {
				w.Header().Set(k, v)
			}
			if f.updateRefStatus != 0 {
				w.WriteHeader(f.updateRefStatus)
				_, _ = w.Write([]byte(f.updateRefBody))
				return
			}
			f.headSHA = body.SHA
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ref":    "refs/heads/" + f.defaultBranch,
				"object": map[string]any{"sha": body.SHA},
			})

		default:
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			resp := rec.Result()
			resp.Request = r
			return resp, nil
		}),
	}
}

func newTestCommitter(t *testing.T, client *http.Client, now time.Time) *Committer {
	t.Helper()
	c, err := NewCommitter(42, 1001, staticTokenProvider{token: testSecretToken}, client,
		WithAPIBaseURL("https://api.github.test"),
		WithNow(func() time.Time { return now }),
	)
	if err != nil {
		t.Fatalf("NewCommitter: %v", err)
	}
	return c
}

func TestNewCommitter_Validation(t *testing.T) {
	tp := staticTokenProvider{token: testSecretToken}
	if _, err := NewCommitter(0, 1, tp, nil); err == nil {
		t.Fatal("expected error for repoID=0")
	}
	if _, err := NewCommitter(1, 0, tp, nil); err == nil {
		t.Fatal("expected error for ownerID=0")
	}
	if _, err := NewCommitter(1, 1, nil, nil); err == nil {
		t.Fatal("expected error for nil token provider")
	}
	c, err := NewCommitter(1, 1, tp, nil)
	if err != nil || c == nil {
		t.Fatalf("NewCommitter defaults: (%v, %v)", c, err)
	}
}

func TestCommitter_HappyPathAndRename(t *testing.T) {
	fg := newHealthyFakeGitHub()
	fg.renameAfterFirstGet = "renamed-space"
	srv := fg.client(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	c := newTestCommitter(t, srv, now)

	head, err := c.Head(context.Background())
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head.Empty || head.CommitSHA != "commit-1" || head.TreeSHA != "tree-1" || head.Repo != "family-space" {
		t.Fatalf("unexpected head: %+v", head)
	}

	sha, changed, err := c.Commit(context.Background(), head, "save space changes",
		[]File{{Path: "sneat/spaces/family1/space.yaml", Content: []byte("type: family\n")}},
		[]string{"sneat/spaces/family1/old.yaml", "sneat/spaces/family1/missing.yaml"},
	)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if !changed || sha != "commit-new" {
		t.Fatalf("Commit = (%q, %v), want (commit-new, true)", sha, changed)
	}
	if fg.lastUpdateForce == nil || *fg.lastUpdateForce {
		t.Fatalf("UpdateRef force = %v, want false", fg.lastUpdateForce)
	}
	if fg.lastCreateTreeBase != "tree-1" {
		t.Fatalf("CreateTree base_tree = %q, want tree-1", fg.lastCreateTreeBase)
	}
	treeRaw, _ := json.Marshal(fg.lastCreateTreeBody)
	if strings.Contains(string(treeRaw), "missing.yaml") {
		t.Fatalf("missing delete path was sent to CreateTree: %s", treeRaw)
	}
	if !strings.Contains(string(treeRaw), `"path":"sneat/spaces/family1/old.yaml","sha":null`) &&
		!strings.Contains(string(treeRaw), `"sha":null,"path":"sneat/spaces/family1/old.yaml"`) {
		t.Fatalf("expected sha:null deletion entry for old.yaml, got: %s", treeRaw)
	}
}

func TestCommitter_SafetyRefusalsBeforeWrite(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		mutate  func(*fakeGitHub)
		wantErr error
	}{
		{"not private", func(f *fakeGitHub) { f.private = false }, ErrNotPrivate},
		{"archived", func(f *fakeGitHub) { f.archived = true }, ErrArchived},
		{"owner changed", func(f *fakeGitHub) { f.ownerID = 9999 }, ErrOwnerChanged},
	}

	for _, tc := range tests {
		t.Run("Head/"+tc.name, func(t *testing.T) {
			fg := newHealthyFakeGitHub()
			tc.mutate(fg)
			srv := fg.client(t)
			c := newTestCommitter(t, srv, now)
			_, err := c.Head(context.Background())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Head err = %v, want %v", err, tc.wantErr)
			}
			assertNoSecretInErr(t, err)
		})

		t.Run("Commit/"+tc.name, func(t *testing.T) {
			fg := newHealthyFakeGitHub()
			srv := fg.client(t)
			c := newTestCommitter(t, srv, now)
			head, err := c.Head(context.Background())
			if err != nil {
				t.Fatalf("Head: %v", err)
			}
			tc.mutate(fg)
			_, _, err = c.Commit(context.Background(), head, "save",
				[]File{{Path: "sneat/README.md", Content: []byte(testSecretContent)}}, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Commit err = %v, want %v", err, tc.wantErr)
			}
			if fg.writeCount != 0 {
				t.Fatalf("writes occurred (%d) despite refusal", fg.writeCount)
			}
			assertNoSecretInErr(t, err)
		})
	}
}

func TestCommitter_TypedErrorsAndRateLimits(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	accessCases := []struct {
		name   string
		status int
		body   string
	}{
		{"401", http.StatusUnauthorized, `{"message":"Bad credentials"}`},
		{"404", http.StatusNotFound, `{"message":"Not Found"}`},
		{"403_no_access", http.StatusForbidden, `{"message":"Resource not accessible by integration"}`},
	}
	for _, tc := range accessCases {
		t.Run(tc.name, func(t *testing.T) {
			fg := newHealthyFakeGitHub()
			fg.getByIDStatus = tc.status
			fg.getByIDBody = tc.body
			srv := fg.client(t)
			c := newTestCommitter(t, srv, now)
			_, err := c.Head(context.Background())
			if !errors.Is(err, ErrNoAccess) {
				t.Fatalf("err = %v, want ErrNoAccess", err)
			}
			assertNoSecretInErr(t, err)
		})
	}

	rateCases := []struct {
		name          string
		status        int
		headers       map[string]string
		body          string
		wantWait      time.Duration
		wantSecondary bool
	}{
		{
			name:          "403_primary_reset",
			status:        http.StatusForbidden,
			headers:       map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(now.Add(90*time.Second).Unix(), 10)},
			body:          `{"message":"API rate limit exceeded"}`,
			wantWait:      90 * time.Second,
			wantSecondary: false,
		},
		{
			name:          "403_secondary_retry_after_seconds",
			status:        http.StatusForbidden,
			headers:       map[string]string{"Retry-After": "45"},
			body:          `{"message":"You have exceeded a secondary rate limit","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api?apiVersion=2022-11-28#about-secondary-rate-limits"}`,
			wantWait:      45 * time.Second,
			wantSecondary: true,
		},
		{
			name:          "429_retry_after_http_date",
			status:        http.StatusTooManyRequests,
			headers:       map[string]string{"Retry-After": now.Add(2 * time.Minute).UTC().Format(http.TimeFormat)},
			body:          `{"message":"Too many requests"}`,
			wantWait:      2 * time.Minute,
			wantSecondary: true,
		},
		{
			name:          "429_fallback_wait",
			status:        http.StatusTooManyRequests,
			headers:       map[string]string{},
			body:          `{"message":"Too many requests"}`,
			wantWait:      time.Minute,
			wantSecondary: true,
		},
	}
	for _, tc := range rateCases {
		t.Run(tc.name, func(t *testing.T) {
			fg := newHealthyFakeGitHub()
			fg.getByIDStatus = tc.status
			fg.getByIDHeaders = tc.headers
			fg.getByIDBody = tc.body
			srv := fg.client(t)
			c := newTestCommitter(t, srv, now)
			_, err := c.Head(context.Background())
			if !errors.Is(err, ErrRateLimited) || !errors.Is(err, &RateLimitError{}) {
				t.Fatalf("err = %v, want RateLimitError", err)
			}
			var rl *RateLimitError
			if !errors.As(err, &rl) {
				t.Fatalf("errors.As RateLimitError failed for %v", err)
			}
			if rl.WaitAfter != tc.wantWait || rl.Secondary != tc.wantSecondary {
				t.Fatalf("RateLimitError = %+v, want WaitAfter=%v Secondary=%v", rl, tc.wantWait, tc.wantSecondary)
			}
			assertNoSecretInErr(t, err)
		})
	}

	// Head moved: must NOT retry inside Commit.
	t.Run("head_moved", func(t *testing.T) {
		fg := newHealthyFakeGitHub()
		fg.updateRefStatus = http.StatusUnprocessableEntity
		fg.updateRefBody = `{"message":"Update is not a fast forward"}`
		srv := fg.client(t)
		c := newTestCommitter(t, srv, now)
		head, err := c.Head(context.Background())
		if err != nil {
			t.Fatalf("Head: %v", err)
		}
		_, _, err = c.Commit(context.Background(), head, "save",
			[]File{{Path: "sneat/spaces/family1/space.yaml", Content: []byte(testSecretContent)}}, nil)
		if !errors.Is(err, ErrHeadMoved) {
			t.Fatalf("err = %v, want ErrHeadMoved", err)
		}
		if fg.updateRefCalls != 1 {
			t.Fatalf("UpdateRef calls = %d, want 1 (must not retry)", fg.updateRefCalls)
		}
		assertNoSecretInErr(t, err)
	})

	// Protected branch (both 422 and 403 branch rules).
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"protected_422", http.StatusUnprocessableEntity, `{"message":"Protected branch update failed"}`},
		{"protected_403_rules", http.StatusForbidden, `{"message":"Repository rule violations found"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fg := newHealthyFakeGitHub()
			fg.updateRefStatus = tc.status
			fg.updateRefBody = tc.body
			srv := fg.client(t)
			c := newTestCommitter(t, srv, now)
			head, err := c.Head(context.Background())
			if err != nil {
				t.Fatalf("Head: %v", err)
			}
			_, _, err = c.Commit(context.Background(), head, "save",
				[]File{{Path: "sneat/spaces/family1/space.yaml", Content: []byte(testSecretContent)}}, nil)
			if !errors.Is(err, ErrProtected) {
				t.Fatalf("err = %v, want ErrProtected", err)
			}
			assertNoSecretInErr(t, err)
		})
	}
}

func TestCommitter_EmptyRepository(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("single_file", func(t *testing.T) {
		fg := newHealthyFakeGitHub()
		fg.empty = true
		srv := fg.client(t)
		c := newTestCommitter(t, srv, now)

		head, err := c.Head(context.Background())
		if err != nil || !head.Empty {
			t.Fatalf("Head = (%+v, %v), want Empty=true", head, err)
		}

		sha, changed, err := c.Commit(context.Background(), head, "initial save",
			[]File{{Path: "sneat/README.md", Content: []byte("hello")}},
			[]string{"sneat/spaces/family1/missing.yaml"},
		)
		if err != nil || !changed || sha != "commit-init" {
			t.Fatalf("Commit = (%q, %v, %v), want (commit-init, true, nil)", sha, changed, err)
		}
		if len(fg.createFilePaths) != 1 || fg.createFilePaths[0] != "sneat/README.md" {
			t.Fatalf("createFilePaths = %v", fg.createFilePaths)
		}
		if fg.createCommitCalls != 0 {
			t.Fatalf("single file on empty repo should not make a second commit, got %d", fg.createCommitCalls)
		}
	})

	t.Run("multiple_files", func(t *testing.T) {
		fg := newHealthyFakeGitHub()
		fg.empty = true
		srv := fg.client(t)
		c := newTestCommitter(t, srv, now)

		head, err := c.Head(context.Background())
		if err != nil || !head.Empty {
			t.Fatalf("Head = (%+v, %v)", head, err)
		}

		sha, changed, err := c.Commit(context.Background(), head, "initial save",
			[]File{
				{Path: "sneat/README.md", Content: []byte("hello")},
				{Path: "sneat/spaces/family1/space.yaml", Content: []byte("type: family\n")},
			},
			nil,
		)
		if err != nil || !changed || sha != "commit-new" {
			t.Fatalf("Commit = (%q, %v, %v), want (commit-new, true, nil)", sha, changed, err)
		}
		if len(fg.createFilePaths) != 1 || fg.createCommitCalls != 1 || fg.updateRefCalls != 1 {
			t.Fatalf("unexpected call counts: createFile=%v createCommit=%d updateRef=%d",
				fg.createFilePaths, fg.createCommitCalls, fg.updateRefCalls)
		}
	})

	t.Run("only_deletes_on_empty_repo", func(t *testing.T) {
		fg := newHealthyFakeGitHub()
		fg.empty = true
		srv := fg.client(t)
		c := newTestCommitter(t, srv, now)
		head, err := c.Head(context.Background())
		if err != nil {
			t.Fatalf("Head: %v", err)
		}
		sha, changed, err := c.Commit(context.Background(), head, "delete missing", nil, []string{"sneat/spaces/family1/missing.yaml"})
		if err != nil || changed || sha != "" {
			t.Fatalf("Commit = (%q, %v, %v), want (\"\", false, nil)", sha, changed, err)
		}
		if fg.writeCount != 0 {
			t.Fatalf("expected 0 writes, got %d", fg.writeCount)
		}
	})

	t.Run("concurrent_init_returns_head_moved", func(t *testing.T) {
		fg := newHealthyFakeGitHub()
		fg.empty = true
		fg.createFileStatus = http.StatusUnprocessableEntity
		fg.createFileBody = `{"message":"Invalid request. \"sha\" wasn't supplied."}`
		srv := fg.client(t)
		c := newTestCommitter(t, srv, now)
		head, err := c.Head(context.Background())
		if err != nil {
			t.Fatalf("Head: %v", err)
		}
		_, _, err = c.Commit(context.Background(), head, "init",
			[]File{{Path: "sneat/README.md", Content: []byte("hello")}}, nil)
		if !errors.Is(err, ErrHeadMoved) {
			t.Fatalf("err = %v, want ErrHeadMoved", err)
		}
	})
}

func TestCommitter_DeleteMissingAndNoChange(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("only_missing_deletes", func(t *testing.T) {
		fg := newHealthyFakeGitHub()
		srv := fg.client(t)
		c := newTestCommitter(t, srv, now)
		head, err := c.Head(context.Background())
		if err != nil {
			t.Fatalf("Head: %v", err)
		}
		sha, changed, err := c.Commit(context.Background(), head, "delete missing", nil, []string{"sneat/spaces/family1/does-not-exist.yaml"})
		if err != nil || changed || sha != "" {
			t.Fatalf("Commit = (%q, %v, %v), want (\"\", false, nil)", sha, changed, err)
		}
		if fg.writeCount != 0 {
			t.Fatalf("expected 0 writes, got %d", fg.writeCount)
		}
	})

	t.Run("no_change_same_blob_sha", func(t *testing.T) {
		fg := newHealthyFakeGitHub()
		fg.recursiveEntries[0]["sha"] = testGitBlobSHA([]byte("same"))
		srv := fg.client(t)
		c := newTestCommitter(t, srv, now)
		head, err := c.Head(context.Background())
		if err != nil {
			t.Fatalf("Head: %v", err)
		}
		fg.writeCount = 0
		sha, changed, err := c.Commit(context.Background(), head, "no change",
			[]File{{Path: "sneat/README.md", Content: []byte("same")}}, nil)
		if err != nil || changed || sha != "" {
			t.Fatalf("Commit = (%q, %v, %v), want (\"\", false, nil)", sha, changed, err)
		}
		if fg.writeCount != 0 || fg.createCommitCalls != 0 || fg.updateRefCalls != 0 {
			t.Fatalf("unexpected writes on unchanged content: writes=%d commits=%d refs=%d", fg.writeCount, fg.createCommitCalls, fg.updateRefCalls)
		}
	})

	t.Run("unchanged_files_omitted_from_tree", func(t *testing.T) {
		fg := newHealthyFakeGitHub()
		fg.recursiveEntries[0]["sha"] = testGitBlobSHA([]byte("same-readme"))
		srv := fg.client(t)
		c := newTestCommitter(t, srv, now)
		head, err := c.Head(context.Background())
		if err != nil {
			t.Fatalf("Head: %v", err)
		}
		sha, changed, err := c.Commit(context.Background(), head, "mixed",
			[]File{
				{Path: "sneat/README.md", Content: []byte("same-readme")},
				{Path: "sneat/spaces/family1/new.yaml", Content: []byte("title: New\n")},
			}, nil)
		if err != nil || !changed || sha != "commit-new" {
			t.Fatalf("Commit = (%q, %v, %v)", sha, changed, err)
		}
		treeRaw, _ := json.Marshal(fg.lastCreateTreeBody)
		if strings.Contains(string(treeRaw), "sneat/README.md") {
			t.Fatalf("unchanged file must be left out of CreateTree: %s", treeRaw)
		}
		if !strings.Contains(string(treeRaw), `"content":"title: New\n"`) {
			t.Fatalf("changed file must have inline content in CreateTree: %s", treeRaw)
		}
	})

	t.Run("no_change_same_tree_sha", func(t *testing.T) {
		fg := newHealthyFakeGitHub()
		fg.createTreeSameSHA = true
		srv := fg.client(t)
		c := newTestCommitter(t, srv, now)
		head, err := c.Head(context.Background())
		if err != nil {
			t.Fatalf("Head: %v", err)
		}
		sha, changed, err := c.Commit(context.Background(), head, "no change",
			[]File{{Path: "sneat/README.md", Content: []byte("different-blob-sha-same-tree")}}, nil)
		if err != nil || changed || sha != "" {
			t.Fatalf("Commit = (%q, %v, %v), want (\"\", false, nil)", sha, changed, err)
		}
		if fg.createCommitCalls != 0 || fg.updateRefCalls != 0 {
			t.Fatalf("unexpected commit/ref writes: commits=%d refs=%d", fg.createCommitCalls, fg.updateRefCalls)
		}
	})
}

func TestCommitter_TruncatedTree(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	fg := newHealthyFakeGitHub()
	fg.treeTruncated = true
	// Only sneat/README.md appeared in the truncated recursive response.
	fg.recursiveEntries = []map[string]any{
		{"path": "sneat/README.md", "mode": "100644", "type": "blob", "sha": "blob-readme"},
	}
	// Non-recursive subtrees for verifying delete paths:
	fg.subtrees["tree-1"] = []map[string]any{
		{"path": "sneat", "mode": "040000", "type": "tree", "sha": "tree-sneat"},
	}
	fg.subtrees["tree-sneat"] = []map[string]any{
		{"path": "spaces", "mode": "040000", "type": "tree", "sha": "tree-spaces"},
	}
	fg.subtrees["tree-spaces"] = []map[string]any{
		{"path": "family1", "mode": "040000", "type": "tree", "sha": "tree-family1"},
		{"path": "huge", "mode": "040000", "type": "tree", "sha": "tree-huge"},
	}
	fg.subtrees["tree-family1"] = []map[string]any{
		{"path": "exists.yaml", "mode": "100644", "type": "blob", "sha": "blob-exists"},
	}
	// A subtree that is itself truncated falls back to GetContents.
	fg.subtreeTruncated["tree-huge"] = true
	fg.contentsExists["sneat/spaces/huge/found.yaml"] = true

	srv := fg.client(t)
	c := newTestCommitter(t, srv, now)
	head, err := c.Head(context.Background())
	if err != nil || !head.TreeTruncated {
		t.Fatalf("Head = (%+v, %v), want TreeTruncated=true", head, err)
	}

	sha, changed, err := c.Commit(context.Background(), head, "cleanup", nil, []string{
		"sneat/README.md",                   // already in partial recursive listing
		"sneat/spaces/family1/exists.yaml",  // found via non-recursive subtree walk
		"sneat/spaces/family1/missing.yaml", // absent in non-recursive subtree walk -> skip
		"sneat/spaces/huge/found.yaml",      // found via contents fallback
		"sneat/spaces/huge/not-found.yaml",  // absent via contents fallback -> skip
		"sneat/spaces/other/no-dir.yaml",    // missing dir -> skip
	})
	if err != nil || !changed || sha != "commit-new" {
		t.Fatalf("Commit = (%q, %v, %v)", sha, changed, err)
	}
	treeRaw, _ := json.Marshal(fg.lastCreateTreeBody)
	for _, want := range []string{"sneat/README.md", "sneat/spaces/family1/exists.yaml", "sneat/spaces/huge/found.yaml"} {
		if !strings.Contains(string(treeRaw), want) {
			t.Errorf("expected delete %q in CreateTree: %s", want, treeRaw)
		}
	}
	for _, skip := range []string{"missing.yaml", "not-found.yaml", "no-dir.yaml"} {
		if strings.Contains(string(treeRaw), skip) {
			t.Errorf("unexpected missing delete %q in CreateTree: %s", skip, treeRaw)
		}
	}
}

func TestCommitter_MaxFilesLimitAnd500FileRequestCount(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	fg := newHealthyFakeGitHub()
	srv := fg.client(t)
	c := newTestCommitter(t, srv, now)
	head, err := c.Head(context.Background())
	if err != nil {
		t.Fatalf("Head: %v", err)
	}

	tooMany := make([]File, MaxFilesPerCommit+1)
	for i := range tooMany {
		tooMany[i] = File{Path: fmt.Sprintf("sneat/spaces/family1/f%d.yaml", i), Content: []byte("a: 1\n")}
	}
	_, _, err = c.Commit(context.Background(), head, "too big", tooMany, nil)
	if !errors.Is(err, ErrTooManyFiles) {
		t.Fatalf("err = %v, want ErrTooManyFiles", err)
	}
	if fg.writeCount != 0 {
		t.Fatalf("expected 0 writes when over limit, got %d", fg.writeCount)
	}

	// 500 files must take the same 4 requests as 1 file (GetByID + CreateTree + CreateCommit + UpdateRef) and 0 CreateBlob calls.
	files500 := tooMany[:MaxFilesPerCommit]
	fg.requestCount = 0
	fg.writeCount = 0
	sha, changed, err := c.Commit(context.Background(), head, "save 500 files", files500, nil)
	if err != nil || !changed || sha != "commit-new" {
		t.Fatalf("Commit(500) = (%q, %v, %v)", sha, changed, err)
	}
	if fg.createBlobCalls != 0 {
		t.Fatalf("createBlobCalls = %d, want 0", fg.createBlobCalls)
	}
	if fg.requestCount != 4 || fg.writeCount != 3 {
		t.Fatalf("500-file Commit requests=%d writes=%d, want requests=4 writes=3", fg.requestCount, fg.writeCount)
	}
	treeEntries, _ := fg.lastCreateTreeBody["tree"].([]any)
	if len(treeEntries) != MaxFilesPerCommit {
		t.Fatalf("CreateTree entries = %d, want %d", len(treeEntries), MaxFilesPerCommit)
	}
}

func TestCommitter_AdditionalErrorAndEdgePaths(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	// Token provider failure and empty token.
	cFailTok, _ := NewCommitter(42, 1001, staticTokenProvider{err: errors.New("mint failed")}, &http.Client{})
	if _, err := cFailTok.Head(context.Background()); err == nil {
		t.Fatal("expected error on token provider failure")
	}
	if _, _, err := cFailTok.Commit(context.Background(), RepoHead{DefaultBranch: "main"}, "msg", nil, nil); err == nil {
		t.Fatal("expected error on token provider failure in Commit")
	}
	cEmptyTok, _ := NewCommitter(42, 1001, staticTokenProvider{token: "   "}, &http.Client{})
	if _, err := cEmptyTok.Head(context.Background()); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("empty token err = %v, want ErrNoAccess", err)
	}

	// Transport/network error (non-GitHub error response).
	netClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		}),
	}
	cNet, _ := NewCommitter(42, 1001, staticTokenProvider{token: testSecretToken}, netClient, WithAPIBaseURL("https://api.github.test"))
	if _, err := cNet.Head(context.Background()); err == nil || errors.Is(err, ErrNoAccess) {
		t.Fatalf("network error = %v", err)
	}

	// Incomplete repo metadata.
	fgMeta := newHealthyFakeGitHub()
	fgMeta.getByIDEmptyMeta = true
	if _, err := newTestCommitter(t, fgMeta.client(t), now).Head(context.Background()); err == nil {
		t.Fatal("expected error on incomplete repo metadata")
	}

	// Head error paths: GetRef non-empty error (500), GetRef 404 "repository is empty", GetCommit 500, GetTree 500.
	fgRef500 := newHealthyFakeGitHub()
	fgRef500.getRefStatus = http.StatusInternalServerError
	fgRef500.getRefBody = `{"message":"boom"}`
	if _, err := newTestCommitter(t, fgRef500.client(t), now).Head(context.Background()); err == nil {
		t.Fatal("expected error on GetRef 500")
	}

	fgRefEmpty404 := newHealthyFakeGitHub()
	fgRefEmpty404.getRefStatus = http.StatusNotFound
	fgRefEmpty404.getRefBody = `{"message":"Git Repository is empty."}`
	if h, err := newTestCommitter(t, fgRefEmpty404.client(t), now).Head(context.Background()); err != nil || !h.Empty {
		t.Fatalf("GetRef 404 empty = (%+v, %v)", h, err)
	}

	fgCommit500 := newHealthyFakeGitHub()
	fgCommit500.getCommitStatus = http.StatusInternalServerError
	fgCommit500.getCommitBody = `{"message":"boom"}`
	if _, err := newTestCommitter(t, fgCommit500.client(t), now).Head(context.Background()); err == nil {
		t.Fatal("expected error on GetCommit 500")
	}

	fgTree500 := newHealthyFakeGitHub()
	fgTree500.getTreeStatus = http.StatusInternalServerError
	fgTree500.getTreeBody = `{"message":"boom"}`
	if _, err := newTestCommitter(t, fgTree500.client(t), now).Head(context.Background()); err == nil {
		t.Fatal("expected error on GetTree 500")
	}

	// Commit argument validation: empty message, invalid upsert path, invalid delete path,
	// duplicate delete + delete replaced by upsert, empty head.DefaultBranch fallback.
	fg := newHealthyFakeGitHub()
	c := newTestCommitter(t, fg.client(t), now)
	head, err := c.Head(context.Background())
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if _, _, err := c.Commit(context.Background(), head, "   ", nil, nil); err == nil {
		t.Fatal("expected error for blank message")
	}
	if _, _, err := c.Commit(context.Background(), head, "msg", []File{{Path: "/abs.yaml"}}, nil); err == nil {
		t.Fatal("expected error for leading slash upsert")
	}
	if _, _, err := c.Commit(context.Background(), head, "msg", []File{{Path: "a/../b.yaml"}}, nil); err == nil {
		t.Fatal("expected error for traversal upsert")
	}
	if _, _, err := c.Commit(context.Background(), head, "msg", nil, []string{"../evil.yaml"}); err == nil {
		t.Fatal("expected error for traversal delete")
	}

	// Empty DefaultBranch on RepoHead falls back to repo default branch; duplicate delete and
	// delete overridden by upsert are deduplicated cleanly.
	headNoBranch := head
	headNoBranch.DefaultBranch = ""
	sha, changed, err := c.Commit(context.Background(), headNoBranch, "msg",
		[]File{{Path: "sneat/spaces/family1/old.yaml", Content: []byte("updated")}},
		[]string{"sneat/spaces/family1/old.yaml", "sneat/spaces/family1/missing.yaml", "sneat/spaces/family1/missing.yaml"},
	)
	if err != nil || !changed || sha != "commit-new" {
		t.Fatalf("Commit dedup/fallback = (%q, %v, %v)", sha, changed, err)
	}

	// Empty repo multi-file when CreateFile omits tree.sha (falls back to GetCommit, including failure).
	fgInitNoTree := newHealthyFakeGitHub()
	fgInitNoTree.empty = true
	fgInitNoTree.createFileNoTreeSHA = true
	cInit := newTestCommitter(t, fgInitNoTree.client(t), now)
	hEmpty, _ := cInit.Head(context.Background())
	if sha, changed, err := cInit.Commit(context.Background(), hEmpty, "init",
		[]File{{Path: "a.yaml", Content: []byte("1")}, {Path: "b.yaml", Content: []byte("2")}}, nil); err != nil || !changed || sha != "commit-new" {
		t.Fatalf("empty repo fallback GetCommit = (%q, %v, %v)", sha, changed, err)
	}

	fgInitFailCommit := newHealthyFakeGitHub()
	fgInitFailCommit.empty = true
	fgInitFailCommit.createFileNoTreeSHA = true
	fgInitFailCommit.getCommitStatus = http.StatusInternalServerError
	cInitFail := newTestCommitter(t, fgInitFailCommit.client(t), now)
	hEmpty2, _ := cInitFail.Head(context.Background())
	if _, _, err := cInitFail.Commit(context.Background(), hEmpty2, "init",
		[]File{{Path: "a.yaml", Content: []byte("1")}, {Path: "b.yaml", Content: []byte("2")}}, nil); err == nil {
		t.Fatal("expected error when initial GetCommit fails")
	}

	// Write step failures: CreateTree 500, CreateCommit 500, UpdateRef 403 archived.
	for _, tc := range []struct {
		name    string
		mutate  func(*fakeGitHub)
		wantErr error
	}{
		{"create_tree_500", func(f *fakeGitHub) { f.createTreeStatus = http.StatusInternalServerError }, nil},
		{"create_commit_500", func(f *fakeGitHub) { f.createCommitStatus = http.StatusInternalServerError }, nil},
		{"update_ref_403_archived", func(f *fakeGitHub) {
			f.updateRefStatus = http.StatusForbidden
			f.updateRefBody = `{"message":"Repository was archived so is read-only."}`
		}, ErrArchived},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fgErr := newHealthyFakeGitHub()
			cErr := newTestCommitter(t, fgErr.client(t), now)
			h, err := cErr.Head(context.Background())
			if err != nil {
				t.Fatalf("Head: %v", err)
			}
			tc.mutate(fgErr)
			_, _, err = cErr.Commit(context.Background(), h, "save",
				[]File{{Path: "sneat/spaces/family1/a.yaml", Content: []byte("x")}}, nil)
			if err == nil {
				t.Fatal("expected error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}

	// Truncated tree edge cases: intermediate entry is a blob (not a tree), subtree fetch error, contents fetch error.
	fgTruncBlob := newHealthyFakeGitHub()
	fgTruncBlob.treeTruncated = true
	fgTruncBlob.recursiveEntries = nil
	fgTruncBlob.subtrees["tree-1"] = []map[string]any{
		{"path": "sneat", "mode": "100644", "type": "blob", "sha": "blob-not-tree"},
	}
	cTB := newTestCommitter(t, fgTruncBlob.client(t), now)
	hTB, _ := cTB.Head(context.Background())
	if _, changed, err := cTB.Commit(context.Background(), hTB, "del", nil, []string{"sneat/child.yaml"}); err != nil || changed {
		t.Fatalf("intermediate blob path = (changed=%v, err=%v), want (false, nil)", changed, err)
	}

	fgTruncSubErr := newHealthyFakeGitHub()
	fgTruncSubErr.treeTruncated = true
	fgTruncSubErr.recursiveEntries = nil
	fgTruncSubErr.getSubtreeStatus = http.StatusInternalServerError
	cTSE := newTestCommitter(t, fgTruncSubErr.client(t), now)
	hTSE, _ := cTSE.Head(context.Background())
	if _, _, err := cTSE.Commit(context.Background(), hTSE, "del", nil, []string{"sneat/a.yaml"}); err == nil {
		t.Fatal("expected error when subtree read fails")
	}

	fgTruncContErr := newHealthyFakeGitHub()
	fgTruncContErr.treeTruncated = true
	fgTruncContErr.recursiveEntries = nil
	fgTruncContErr.subtreeTruncated["tree-1"] = true
	fgTruncContErr.getContentsStatus = http.StatusInternalServerError
	cTCE := newTestCommitter(t, fgTruncContErr.client(t), now)
	hTCE, _ := cTCE.Head(context.Background())
	if _, _, err := cTCE.Commit(context.Background(), hTCE, "del", nil, []string{"sneat/a.yaml"}); err == nil {
		t.Fatal("expected error when GetContents fallback fails")
	}

	// Non-GitHub error passed to isEmptyRepoError.
	if isEmptyRepoError(errors.New("plain error")) {
		t.Fatal("isEmptyRepoError should be false for plain error")
	}
}

func assertNoSecretInErr(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	s := err.Error()
	if strings.Contains(s, testSecretToken) {
		t.Errorf("token leaked into error: %s", s)
	}
	if strings.Contains(s, testSecretContent) {
		t.Errorf("file content leaked into error: %s", s)
	}
}
