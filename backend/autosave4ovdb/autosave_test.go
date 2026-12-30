package autosave4ovdb

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/internal/faultdb"
	"github.com/sneat-co/ovdb/backend/save4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

var baseNow = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

type queuedItem struct {
	task  Task
	delay time.Duration
}

type fakeQueue struct {
	mu      sync.Mutex
	items   []queuedItem
	failN   int
	failErr error
}

func (q *fakeQueue) Enqueue(_ context.Context, task Task, delay time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failN > 0 {
		q.failN--
		if q.failErr != nil {
			return q.failErr
		}
		return errors.New("queue unavailable")
	}
	q.items = append(q.items, queuedItem{task: task, delay: delay})
	return nil
}

func (q *fakeQueue) snapshot() []queuedItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.items)
}

func (q *fakeQueue) pop() (queuedItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return queuedItem{}, false
	}
	item := q.items[0]
	q.items = q.items[1:]
	return item, true
}

// fakeRepo models an in-memory GitHub repository with exact-head CAS semantics,
// supporting concurrent commits, safety checks, and hooks before Head/Commit.
type fakeRepo struct {
	mu        sync.Mutex
	repoID    int64
	ownerID   int64
	private   bool
	archived  bool
	protected bool
	noAccess  bool
	headSeq   int
	files     map[string]string
	messages  []string

	headErr   error
	commitErr error
	onHead    func()
	onCommit  func()
}

func newFakeRepo(repoID, ownerID int64) *fakeRepo {
	return &fakeRepo{
		repoID:  repoID,
		ownerID: ownerID,
		private: true,
		headSeq: 1,
		files:   make(map[string]string),
	}
}

func (r *fakeRepo) blobSHA(content string) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00%s", len(content), content)
	return hex.EncodeToString(h.Sum(nil))
}

func (r *fakeRepo) committerFor(expectedOwnerID int64) Committer {
	return &fakeRepoCommitter{repo: r, expectedOwnerID: expectedOwnerID}
}

type fakeRepoCommitter struct {
	repo            *fakeRepo
	expectedOwnerID int64
}

func (c *fakeRepoCommitter) checkAccess() error {
	if c.repo.noAccess {
		return save4ovdb.ErrNoAccess
	}
	if !c.repo.private {
		return save4ovdb.ErrNotPrivate
	}
	if c.repo.archived {
		return save4ovdb.ErrArchived
	}
	if c.repo.ownerID != c.expectedOwnerID {
		return save4ovdb.ErrOwnerChanged
	}
	return nil
}

func (c *fakeRepoCommitter) Head(context.Context) (save4ovdb.RepoHead, error) {
	c.repo.mu.Lock()
	hook := c.repo.onHead
	c.repo.mu.Unlock()
	if hook != nil {
		hook()
	}

	c.repo.mu.Lock()
	defer c.repo.mu.Unlock()
	if c.repo.headErr != nil {
		return save4ovdb.RepoHead{}, c.repo.headErr
	}
	if err := c.checkAccess(); err != nil {
		return save4ovdb.RepoHead{}, err
	}
	paths := make(map[string]string, len(c.repo.files))
	for p, body := range c.repo.files {
		paths[p] = c.repo.blobSHA(body)
	}
	return save4ovdb.RepoHead{
		RepositoryID:  c.repo.repoID,
		OwnerID:       c.repo.ownerID,
		Owner:         "alice",
		Repo:          "vault",
		DefaultBranch: "main",
		CommitSHA:     fmt.Sprintf("commit-%d", c.repo.headSeq),
		TreeSHA:       fmt.Sprintf("tree-%d", c.repo.headSeq),
		Paths:         paths,
	}, nil
}

func (c *fakeRepoCommitter) Commit(_ context.Context, head save4ovdb.RepoHead, message string, upserts []save4ovdb.File, deletePaths []string) (string, bool, error) {
	c.repo.mu.Lock()
	hook := c.repo.onCommit
	c.repo.mu.Unlock()
	if hook != nil {
		hook()
	}

	c.repo.mu.Lock()
	defer c.repo.mu.Unlock()
	if c.repo.commitErr != nil {
		return "", false, c.repo.commitErr
	}
	if err := c.checkAccess(); err != nil {
		return "", false, err
	}
	if c.repo.protected {
		return "", false, save4ovdb.ErrProtected
	}
	if len(upserts)+len(deletePaths) > save4ovdb.MaxFilesPerCommit {
		return "", false, save4ovdb.ErrTooManyFiles
	}
	curSHA := fmt.Sprintf("commit-%d", c.repo.headSeq)
	if head.CommitSHA != curSHA {
		return "", false, save4ovdb.ErrHeadMoved
	}
	changed := false
	for _, f := range upserts {
		if prev, ok := c.repo.files[f.Path]; !ok || prev != string(f.Content) {
			changed = true
		}
	}
	for _, p := range deletePaths {
		if _, ok := c.repo.files[p]; ok {
			changed = true
		}
	}
	if !changed {
		return "", false, nil
	}
	for _, f := range upserts {
		c.repo.files[f.Path] = string(f.Content)
	}
	for _, p := range deletePaths {
		delete(c.repo.files, p)
	}
	c.repo.headSeq++
	c.repo.messages = append(c.repo.messages, message)
	return fmt.Sprintf("commit-%d", c.repo.headSeq), true, nil
}

func (r *fakeRepo) file(path string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.files[path]
	return v, ok
}

func (r *fakeRepo) allPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.files))
	for p := range r.files {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func (r *fakeRepo) allMessages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.messages)
}

func seqVersions() func() string {
	var n atomic.Int64
	return func() string {
		return fmt.Sprintf("v-%d", n.Add(1))
	}
}

func putGrant(t *testing.T, db dal.DB, spaceID string, g dbo4ovdb.GitHubGrantDbo) {
	t.Helper()
	if g.LastSavedAt.IsZero() {
		g.LastSavedAt = baseNow.Add(-time.Hour)
	}
	putNeverSavedGrant(t, db, spaceID, g)
}

// putNeverSavedGrant stores a connection whose first save has not finished.
func putNeverSavedGrant(t *testing.T, db dal.DB, spaceID string, g dbo4ovdb.GitHubGrantDbo) {
	t.Helper()
	if g.CreatedAt.IsZero() {
		g.CreatedAt = baseNow
		g.CreatedBy = "admin"
	}
	if g.Branch == "" {
		g.Branch = "main"
	}
	if g.Repo == "" {
		g.Repo = "alice/vault"
	}
	if g.InstallationID == 0 {
		g.InstallationID = 77
	}
	entry := dal4ovdb.NewGitHubGrantEntryWithData(coretypes.SpaceID(spaceID), &g)
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, entry.Record)
	}); err != nil {
		t.Fatalf("putGrant: %v", err)
	}
}

func getGrant(t *testing.T, db dal.DB, spaceID string) dbo4ovdb.GitHubGrantDbo {
	t.Helper()
	entry := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(spaceID))
	if err := db.Get(context.Background(), entry.Record); err != nil {
		t.Fatalf("getGrant: %v", err)
	}
	return *entry.Data
}

func putRecord(t *testing.T, db dal.DB, obs *Observer, spaceID, recordPath string, data map[string]any) {
	t.Helper()
	key, ok := recordKeyForPath(spaceID, recordPath)
	if !ok {
		t.Fatalf("invalid key path: %s / %s", spaceID, recordPath)
	}
	keys := []*record.Key{key}
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		if err := tx.Set(ctx, record.NewRecordWithData(key, data)); err != nil {
			return err
		}
		if obs != nil {
			return obs.BeforeCommit(ctx, db, tx, keys)
		}
		return nil
	}); err != nil {
		t.Fatalf("putRecord(%s): %v", recordPath, err)
	}
	if obs != nil {
		obs.AfterCommit(context.Background(), keys)
	}
}

func deleteRecord(t *testing.T, db dal.DB, obs *Observer, spaceID, recordPath string) {
	t.Helper()
	key, ok := recordKeyForPath(spaceID, recordPath)
	if !ok {
		t.Fatalf("invalid key path: %s / %s", spaceID, recordPath)
	}
	keys := []*record.Key{key}
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		if err := tx.Delete(ctx, key); err != nil {
			return err
		}
		if obs != nil {
			return obs.BeforeCommit(ctx, db, tx, keys)
		}
		return nil
	}); err != nil {
		t.Fatalf("deleteRecord(%s): %v", recordPath, err)
	}
	if obs != nil {
		obs.AfterCommit(context.Background(), keys)
	}
}

func listPending(t *testing.T, db dal.DB, spaceID string) []PendingRecord {
	t.Helper()
	items, err := readPendingRecords(context.Background(), db, spaceID, 1000)
	if err != nil {
		t.Fatalf("listPending: %v", err)
	}
	out := make([]PendingRecord, len(items))
	for i, it := range items {
		out[i] = it.rec
	}
	return out
}

func newTestHarness(t *testing.T, repo *fakeRepo) (dal.DB, *fakeQueue, *Observer, *Saver, *time.Time) {
	t.Helper()
	db := sneatcoretesting.NewInMemoryTestDB()
	q := &fakeQueue{}
	now := baseNow
	clock := func() time.Time { return now }
	obs, err := NewObserver(ObserverConfig{
		Queue:      q,
		Clock:      clock,
		VersionGen: seqVersions(),
	})
	if err != nil {
		t.Fatalf("NewObserver: %v", err)
	}
	saver, err := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return db, nil },
		Queue: q,
		CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			return repo.committerFor(g.OwnerID), nil
		},
		Clock: clock,
	})
	if err != nil {
		t.Fatalf("NewSaver: %v", err)
	}
	return db, q, obs, saver, &now
}

// 1. Change during the save is saved by the next run.
func TestChangeDuringSaveIsSavedByNextRun(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, obs, saver, now := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, obs, "fam1", "listus/lists/buy!groceries", map[string]any{
		"type": "buy", "title": "Groceries", "items": []any{map[string]any{"title": "Milk"}},
	})

	// Intercept Commit (after the record was read) to write Bread concurrently.
	mutated := false
	repo.onCommit = func() {
		if mutated {
			return
		}
		mutated = true
		putRecord(t, db, obs, "fam1", "listus/lists/buy!groceries", map[string]any{
			"type": "buy", "title": "Groceries",
			"items": []any{map[string]any{"title": "Milk"}, map[string]any{"title": "Bread"}},
		})
	}

	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	got1, ok := repo.file("sneat/spaces/fam1/listus/lists/buy!groceries.yaml")
	if !ok || !strings.Contains(got1, "Milk") || strings.Contains(got1, "Bread") {
		t.Fatalf("after first run:\n%s", got1)
	}
	// Waiting record must STILL exist because its version changed during the save.
	if pending := listPending(t, db, "fam1"); len(pending) != 1 {
		t.Fatalf("expected 1 pending record left for newer version, got %+v", pending)
	}

	// Next run commits the newer version and clears the pending record.
	*now = now.Add(NormalEnqueueDelay)
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	got2, _ := repo.file("sneat/spaces/fam1/listus/lists/buy!groceries.yaml")
	if !strings.Contains(got2, "Bread") {
		t.Fatalf("after second run expected Bread:\n%s", got2)
	}
	if pending := listPending(t, db, "fam1"); len(pending) != 0 {
		t.Fatalf("expected 0 pending records after second run, got %+v", pending)
	}
	if len(q.snapshot()) == 0 {
		t.Fatal("expected tasks to have been enqueued")
	}
	// Commit messages contain only counts, never names/titles/IDs.
	for _, msg := range repo.allMessages() {
		if strings.Contains(msg, "Groceries") || strings.Contains(msg, "Milk") || strings.Contains(msg, "fam1") {
			t.Errorf("commit message leaked data: %q", msg)
		}
	}
}

// 2. Two runs at once (race + ErrHeadMoved retry + requeue after 3 restarts).
func TestTwoRunsAtOnceAndHeadMovedRequeue(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, obs, saver, now := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, obs, "fam1", "listus/lists/buy!groceries", map[string]any{
		"type": "buy", "title": "Groceries", "items": []any{map[string]any{"title": "Old"}},
	})

	// Two runs start concurrently; run1 pauses before Commit while run2 updates the record and commits first.
	paused := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	repo.onCommit = func() {
		if calls.Add(1) == 1 {
			close(paused)
			<-release
		}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- saver.Run(context.Background(), Task{SpaceID: "fam1"})
	}()
	<-paused

	// Faster run updates record and commits newer content first.
	putRecord(t, db, obs, "fam1", "listus/lists/buy!groceries", map[string]any{
		"type": "buy", "title": "Groceries", "items": []any{map[string]any{"title": "Newer"}},
	})
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("fast run: %v", err)
	}
	close(release)
	if err := <-errCh; err != nil {
		t.Fatalf("slow run: %v", err)
	}

	got, _ := repo.file("sneat/spaces/fam1/listus/lists/buy!groceries.yaml")
	if !strings.Contains(got, "Newer") || strings.Contains(got, "Old") {
		t.Fatalf("repo must end with Newer, got:\n%s", got)
	}

	// Persistent ErrHeadMoved: restarts at most 3 times (4 commit attempts), then requeues without breaking grant.
	*now = now.Add(NormalEnqueueDelay)
	q.items = nil
	putRecord(t, db, obs, "fam1", "listus/lists/buy!groceries", map[string]any{
		"type": "buy", "title": "Groceries", "items": []any{map[string]any{"title": "Contended"}},
	})
	q.items = nil
	var headMovedAttempts atomic.Int32
	repo.onCommit = func() {
		headMovedAttempts.Add(1)
		repo.mu.Lock()
		repo.headSeq++ // move head under every commit
		repo.mu.Unlock()
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("Run under persistent head movement: %v", err)
	}
	if got := headMovedAttempts.Load(); got != 4 {
		t.Fatalf("commit attempts = %d, want 4 (1 initial + 3 restarts)", got)
	}
	queued := q.snapshot()
	if len(queued) != 1 || queued[0].delay != NormalEnqueueDelay || queued[0].task.Attempt != 1 {
		t.Fatalf("expected 1 requeued task after 3 restarts, got %+v", queued)
	}
	if g := getGrant(t, db, "fam1"); g.Status != dbo4ovdb.GitHubGrantStatusActive {
		t.Fatalf("ErrHeadMoved must not mark grant broken, status=%s", g.Status)
	}
}

// 3. Transaction that is retried (Firestore contention).
func TestRetriedTransaction(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	rawDB, q, obs, saver, _ := newTestHarness(t, repo)
	putGrant(t, rawDB, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, rawDB, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})

	contendedDB := faultdb.Contended{DB: rawDB}
	key, _ := recordKeyForPath("fam1", "listus/lists/buy!groceries")
	keys := []*record.Key{key}
	if err := contendedDB.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		if err := tx.Set(ctx, record.NewRecordWithData(key, map[string]any{"type": "buy", "title": "Groceries"})); err != nil {
			return err
		}
		return obs.BeforeCommit(ctx, contendedDB, tx, keys)
	}); err != nil {
		t.Fatalf("contended tx: %v", err)
	}
	obs.AfterCommit(context.Background(), keys)

	// Each attempt of a retried transaction queues its own task.
	if got := len(q.snapshot()); got != 2 {
		t.Fatalf("queued tasks = %d, want 2 (one per tx attempt)", got)
	}
	pending := listPending(t, rawDB, "fam1")
	if len(pending) != 1 || pending[0].Version != "v-2" {
		t.Fatalf("expected second attempt's version v-2, got %+v", pending)
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok := repo.file("sneat/spaces/fam1/listus/lists/buy!groceries.yaml"); !ok {
		t.Fatal("expected list saved after retried tx")
	}
}

// 4. Queue failure before commit: change succeeds, AfterCommit retries once.
func TestQueueFailureBeforeCommitRetriesInAfterCommit(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, obs, _, _ := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	q.failN = 1 // fail inside BeforeCommit, succeed inside AfterCommit

	putRecord(t, db, obs, "fam1", "listus/lists/buy!groceries", map[string]any{"type": "buy", "title": "Groceries"})

	if pending := listPending(t, db, "fam1"); len(pending) != 1 {
		t.Fatalf("expected waiting record written despite queue error, got %+v", pending)
	}
	queued := q.snapshot()
	if len(queued) != 1 || queued[0].task.SpaceID != "fam1" || queued[0].delay != NormalEnqueueDelay {
		t.Fatalf("expected AfterCommit retry to enqueue once with 10s delay, got %+v", queued)
	}
}

// 5. Asset made private is removed in shared Space, kept in personal Space.
func TestAssetMadePrivateIsRemoved(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, _, obs, saver, now := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, obs, "fam1", "assetus/assets/a1", map[string]any{
		"name": "Car", "category": "vehicles", "visibility": "family",
	})
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("initial save: %v", err)
	}
	if _, ok := repo.file("sneat/spaces/fam1/assetus/assets/a1.yaml"); !ok {
		t.Fatal("expected public/family asset saved")
	}

	// Mark asset private -> next run deletes its file.
	*now = now.Add(NormalEnqueueDelay)
	putRecord(t, db, obs, "fam1", "assetus/assets/a1", map[string]any{
		"name": "Car", "category": "vehicles", "visibility": "private",
	})
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("private save: %v", err)
	}
	if _, ok := repo.file("sneat/spaces/fam1/assetus/assets/a1.yaml"); ok {
		t.Fatal("private asset file must be removed in shared Space")
	}

	// Personal Space keeps private assets.
	putGrant(t, db, "pers1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "pers1", "", map[string]any{"type": "personal", "title": "Me"})
	putRecord(t, db, obs, "pers1", "assetus/assets/p1", map[string]any{
		"name": "Diary", "category": "books", "visibility": "private",
	})
	if err := saver.Run(context.Background(), Task{SpaceID: "pers1"}); err != nil {
		t.Fatalf("personal save: %v", err)
	}
	if _, ok := repo.file("sneat/spaces/pers1/assetus/assets/p1.yaml"); !ok {
		t.Fatal("private asset must be kept in personal Space")
	}
}

// 6. Deleted record (and short-lived record created & deleted before save).
func TestDeletedRecord(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, _, obs, saver, now := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, obs, "fam1", "listus/lists/buy!groceries", map[string]any{"type": "buy", "title": "Groceries"})
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, ok := repo.file("sneat/spaces/fam1/listus/lists/buy!groceries.yaml"); !ok {
		t.Fatal("expected file before delete")
	}

	// Delete the saved list AND create+delete a short-lived list before the next save.
	*now = now.Add(NormalEnqueueDelay)
	deleteRecord(t, db, obs, "fam1", "listus/lists/buy!groceries")
	putRecord(t, db, obs, "fam1", "listus/lists/temp", map[string]any{"type": "buy", "title": "Temp"})
	deleteRecord(t, db, obs, "fam1", "listus/lists/temp")

	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("delete run: %v", err)
	}
	if _, ok := repo.file("sneat/spaces/fam1/listus/lists/buy!groceries.yaml"); ok {
		t.Fatal("deleted record file must be removed")
	}
	if pending := listPending(t, db, "fam1"); len(pending) != 0 {
		t.Fatalf("expected pending cleared, got %+v", pending)
	}
}

// 7. Two Spaces in one repository do not touch each other (nor unrelated repo files).
func TestTwoSpacesInOneRepoDoNotTouchEachOther(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	repo.files["notes.md"] = "user file"
	repo.files["sneat/spaces/fam1/listus/lists/stale.yaml"] = "stale"
	repo.files["sneat/spaces/fam10/listus/lists/keep.yaml"] = "other space with prefix overlap"

	db, _, _, saver, _ := newTestHarness(t, repo)
	for _, s := range []struct {
		id, typ string
	}{{"fam1", "family"}, {"fam10", "family"}} {
		putGrant(t, db, s.id, dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
		})
		putRecord(t, db, nil, s.id, "", map[string]any{"type": s.typ, "title": s.id})
	}
	putRecord(t, db, nil, "fam1", "listus/lists/l1", map[string]any{"type": "buy", "title": "L1"})
	putRecord(t, db, nil, "fam10", "listus/lists/l2", map[string]any{"type": "buy", "title": "L2"})

	if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
		t.Fatalf("full run fam1: %v", err)
	}
	if _, ok := repo.file("notes.md"); !ok {
		t.Error("unrelated root file was touched")
	}
	if _, ok := repo.file("sneat/spaces/fam10/listus/lists/keep.yaml"); !ok {
		t.Error("other Space's folder was touched")
	}
	if _, ok := repo.file("sneat/spaces/fam1/listus/lists/stale.yaml"); ok {
		t.Error("stale file in fam1 was not deleted")
	}
	if _, ok := repo.file("sneat/README.md"); !ok {
		t.Error("sneat/README.md was not written")
	}
	if _, ok := repo.file("sneat/spaces/fam1/space.yaml"); !ok {
		t.Error("fam1/space.yaml was not written")
	}
	if _, ok := repo.file("sneat/spaces/fam1/listus/lists/l1.yaml"); !ok {
		t.Error("fam1/listus/lists/l1.yaml was not written")
	}
}

// 8 & 9. Full run batching: record created during a full run is not deleted;
// record changed between two batches keeps the newer content; StartSaving queues now + 2m.
func TestFullRunBatchingConcurrentCreateAndEdit(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	repo.files["sneat/spaces/fam1/listus/lists/gone.yaml"] = "deleted record"
	repo.files["sneat/spaces/fam1/stray.txt"] = "stray file"
	repo.files["sneat/spaces/fam1/assetus/assets/priv.yaml"] = "was public now private"

	db := sneatcoretesting.NewInMemoryTestDB()
	q := &fakeQueue{}
	now := baseNow
	clock := func() time.Time { return now }
	obs, err := NewObserver(ObserverConfig{Queue: q, Clock: clock, VersionGen: seqVersions()})
	if err != nil {
		t.Fatal(err)
	}
	saver, err := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return db, nil },
		Queue: q,
		CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			return repo.committerFor(g.OwnerID), nil
		},
		Clock:     clock,
		BatchSize: 3, // force multiple batches
	})
	if err != nil {
		t.Fatal(err)
	}

	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, nil, "fam1", "contactus/contacts/c1", map[string]any{"type": "person", "title": "Alice v1"})
	putRecord(t, db, nil, "fam1", "contactus/contacts/c2", map[string]any{"type": "person", "title": "Bob"})
	putRecord(t, db, nil, "fam1", "assetus/assets/priv", map[string]any{"name": "Secret", "visibility": "private"})
	putRecord(t, db, nil, "fam1", "listus/lists/l1", map[string]any{"type": "buy", "title": "L1"})

	// StartSaving queues immediate full run and 2-minute delayed full run.
	if err := saver.StartSaving(context.Background(), "fam1"); err != nil {
		t.Fatalf("StartSaving: %v", err)
	}
	first, ok := q.pop()
	if !ok || !first.task.Full || first.delay != 0 {
		t.Fatalf("first StartSaving task = %+v", first)
	}
	second, ok := q.pop()
	if !ok || !second.task.Full || second.delay != 2*time.Minute {
		t.Fatalf("second StartSaving task = %+v", second)
	}

	// Run batch 1 (README + space.yaml + c1).
	if err := saver.Run(context.Background(), first.task); err != nil {
		t.Fatalf("batch 1: %v", err)
	}
	nextBatch, ok := q.pop()
	if !ok || !nextBatch.task.Full || nextBatch.task.Cursor == "" || nextBatch.delay != NormalEnqueueDelay {
		t.Fatalf("expected queued batch 2 with cursor and 10s delay, got %+v", nextBatch)
	}

	// Between batch 1 and batch 2:
	// (a) Update c1 (already saved in batch 1) to v2 and save it via normal run.
	now = now.Add(NormalEnqueueDelay)
	putRecord(t, db, obs, "fam1", "contactus/contacts/c1", map[string]any{"type": "person", "title": "Alice v2"})
	// (b) Create a brand new contact c0 (sorts before c1!) and save it via normal run.
	putRecord(t, db, obs, "fam1", "contactus/contacts/c0", map[string]any{"type": "person", "title": "Zoe New"})
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("interleaved normal run: %v", err)
	}
	// Drain normal tasks enqueued by obs.
	q.items = nil

	// Drain remaining full-run batches.
	cur := nextBatch.task
	for batches := 0; ; batches++ {
		if batches > 10 {
			t.Fatal("full run did not terminate")
		}
		if err := saver.Run(context.Background(), cur); err != nil {
			t.Fatalf("batch %d: %v", batches+2, err)
		}
		nxt, has := q.pop()
		if !has {
			break
		}
		cur = nxt.task
	}

	// c1 kept newer v2 content; c0 created during full run was NOT deleted; gone/stray/priv WERE deleted.
	if got, _ := repo.file("sneat/spaces/fam1/contactus/contacts/c1.yaml"); !strings.Contains(got, "Alice v2") {
		t.Fatalf("c1 lost newer content:\n%s", got)
	}
	if got, ok := repo.file("sneat/spaces/fam1/contactus/contacts/c0.yaml"); !ok || !strings.Contains(got, "Zoe New") {
		t.Fatalf("c0 created during full run was deleted or wrong: ok=%v\n%s", ok, got)
	}
	for _, deleted := range []string{
		"sneat/spaces/fam1/listus/lists/gone.yaml",
		"sneat/spaces/fam1/stray.txt",
		"sneat/spaces/fam1/assetus/assets/priv.yaml",
	} {
		if _, ok := repo.file(deleted); ok {
			t.Errorf("expected %s to be deleted in cleanup", deleted)
		}
	}
}

// 10. Reconnect to another repository during a run.
func TestReconnectToAnotherRepoDuringRun(t *testing.T) {
	repoA := newFakeRepo(100, 1001)
	repoB := newFakeRepo(200, 2002)
	db := sneatcoretesting.NewInMemoryTestDB()
	q := &fakeQueue{}
	now := baseNow
	obs, _ := NewObserver(ObserverConfig{Queue: q, Clock: func() time.Time { return now }, VersionGen: seqVersions()})
	saver, _ := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return db, nil },
		Queue: q,
		CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			if g.RepositoryID == 100 {
				return repoA.committerFor(g.OwnerID), nil
			}
			return repoB.committerFor(g.OwnerID), nil
		},
		Clock: func() time.Time { return now },
	})

	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 100, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"type": "buy", "title": "L1"})

	// During Repo A's commit, admin reconnects fam1 to Repo B.
	repoA.onCommit = func() {
		putNeverSavedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 200, OwnerID: 2002,
		})
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	g := getGrant(t, db, "fam1")
	if g.RepositoryID != 200 || g.LastCommit != "" || !g.LastSavedAt.IsZero() {
		t.Fatalf("Repo A run must not overwrite Repo B's grant: %+v", g)
	}
	// Pending record was NOT cleared by Repo A since grant moved to Repo B.
	if pending := listPending(t, db, "fam1"); len(pending) != 1 {
		t.Fatalf("expected pending preserved for Repo B, got %+v", pending)
	}

	// Also verify Repo A failing with ErrNotPrivate after reconnect does NOT break Repo B's grant.
	repoC := newFakeRepo(300, 3003)
	repoC.private = false
	repoC.onHead = func() {
		putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 200, OwnerID: 2002,
		})
	}
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 300, OwnerID: 3003,
	})
	saver2, _ := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return db, nil },
		Queue: q,
		CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			return repoC.committerFor(g.OwnerID), nil
		},
		Clock: func() time.Time { return now },
	})
	if err := saver2.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("Run repoC: %v", err)
	}
	g = getGrant(t, db, "fam1")
	if g.RepositoryID != 200 || !g.AutoSave || g.Status != dbo4ovdb.GitHubGrantStatusActive {
		t.Fatalf("Repo C failure must not touch Repo B grant: %+v", g)
	}
}

// 11. Public repository (and owner changed) stops for good and commits nothing.
func TestPublicRepoAndOwnerChangedStopSaving(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mutate      func(*fakeRepo)
		wantFailure string
	}{
		{"public_repo", func(r *fakeRepo) { r.private = false }, dbo4ovdb.GitHubGrantFailureNotPrivate},
		{"owner_changed", func(r *fakeRepo) { r.ownerID = 9999 }, dbo4ovdb.GitHubGrantFailureOwnerChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeRepo(42, 1001)
			tc.mutate(repo)
			db, q, obs, saver, _ := newTestHarness(t, repo)
			putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
				Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			})
			putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"type": "buy", "title": "L1"})
			q.items = nil

			if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(repo.allPaths()) != 0 {
				t.Fatalf("expected nothing committed, got %v", repo.allPaths())
			}
			if len(q.snapshot()) != 0 {
				t.Fatalf("expected no requeue on final stop, got %+v", q.snapshot())
			}
			g := getGrant(t, db, "fam1")
			if g.Status != dbo4ovdb.GitHubGrantStatusBroken || g.LastFailure != tc.wantFailure || g.AutoSave {
				t.Fatalf("grant = %+v, want broken/%s/autoSave=false", g, tc.wantFailure)
			}
		})
	}
}

// countingDB counts Get calls on grant keys to prove 60-second caching.
type countingDB struct {
	dal.DB
	grantGets atomic.Int64
	failGet   atomic.Bool
}

func (c *countingDB) Get(ctx context.Context, r record.Record) error {
	if r.Key().Collection() == "grants" {
		c.grantGets.Add(1)
		if c.failGet.Load() {
			return errors.New("db unavailable")
		}
	}
	return c.DB.Get(ctx, r)
}

// 12. Not connected Space writes nothing and is read at most once in 60 seconds;
// grant read failure treats Space as connected; unsupported keys cost nothing; bounded cache is thread-safe.
func TestObserverCachingNotConnectedAndErrors(t *testing.T) {
	baseDB := sneatcoretesting.NewInMemoryTestDB()
	cdb := &countingDB{DB: baseDB}
	q := &fakeQueue{}
	now := baseNow
	obs, err := NewObserver(ObserverConfig{
		Queue:           q,
		Clock:           func() time.Time { return now },
		VersionGen:      seqVersions(),
		MaxCacheEntries: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unsupported keys (invites, grants, user records, nil) cost nothing (0 DB reads).
	unsupportedKeys := []*record.Key{
		nil,
		record.NewKeyWithID("users", "u1"),
		dal4ovdb.NewGitHubGrantKey("s_none"),
		dbo4spaceus.NewSpaceModuleItemKey("s_none", "invitus", "invites", "i1"),
		dbo4spaceus.NewSpaceModuleKey("s_none", "contactus"),
	}
	if err := cdb.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return obs.BeforeCommit(ctx, cdb, tx, unsupportedKeys)
	}); err != nil {
		t.Fatal(err)
	}
	obs.AfterCommit(context.Background(), unsupportedKeys)
	if cdb.grantGets.Load() != 0 {
		t.Fatalf("unsupported keys triggered %d grant reads", cdb.grantGets.Load())
	}

	// Not connected Space (no grant): 5 writes within 59s -> at most 1 grant read, 0 pending, 0 queued.
	for i := range 5 {
		putRecord(t, cdb, obs, "s_none", fmt.Sprintf("listus/lists/l%d", i), map[string]any{"title": "X"})
		now = now.Add(10 * time.Second) // total 50s after 5 writes
	}
	if got := cdb.grantGets.Load(); got != 1 {
		t.Fatalf("grant reads within 60s = %d, want 1", got)
	}
	if pending := listPending(t, baseDB, "s_none"); len(pending) != 0 {
		t.Fatalf("not connected Space wrote pending: %+v", pending)
	}
	if len(q.snapshot()) != 0 {
		t.Fatalf("not connected Space queued tasks: %+v", q.snapshot())
	}

	// After 60 seconds cache expires -> next write reads grant again.
	now = now.Add(15 * time.Second) // 65s since first read
	putRecord(t, cdb, obs, "s_none", "listus/lists/l9", map[string]any{"title": "Y"})
	if got := cdb.grantGets.Load(); got != 2 {
		t.Fatalf("grant reads after 60s = %d, want 2", got)
	}

	// Bounded cache eviction (MaxCacheEntries=2) and concurrency safety.
	var wg sync.WaitGroup
	for i := range 6 {
		id := fmt.Sprintf("s_evict_%d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, _ := recordKeyForPath(id, "listus/lists/a")
			_ = cdb.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
				return obs.BeforeCommit(ctx, cdb, tx, []*record.Key{k})
			})
		}()
	}
	wg.Wait()
	obs.mu.Lock()
	cacheLen := len(obs.cache)
	obs.mu.Unlock()
	if cacheLen > 2 {
		t.Fatalf("cache grew past bound 2: %d", cacheLen)
	}

	// Grant read failure treats Space as connected (writes waiting record, does not fail tx).
	cdb.failGet.Store(true)
	putRecord(t, cdb, obs, "s_failread", "listus/lists/l1", map[string]any{"title": "Z"})
	cdb.failGet.Store(false)
	if pending := listPending(t, baseDB, "s_failread"); len(pending) != 1 {
		t.Fatalf("expected 1 waiting record on grant read failure, got %+v", pending)
	}

	// Broken grant with autoSave=true still collects waiting records; revoked grant does not.
	putGrant(t, baseDB, "s_broken", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusBroken, LastFailure: dbo4ovdb.GitHubGrantFailureNoAccess,
		AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putGrant(t, baseDB, "s_revoked", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusRevoked, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, cdb, obs, "s_broken", "listus/lists/l1", map[string]any{"title": "B"})
	putRecord(t, cdb, obs, "s_revoked", "listus/lists/l1", map[string]any{"title": "R"})
	if len(listPending(t, baseDB, "s_broken")) != 1 {
		t.Fatal("broken retrying grant must still collect waiting records")
	}
	if len(listPending(t, baseDB, "s_revoked")) != 0 {
		t.Fatal("revoked grant must not collect waiting records")
	}
}

// 13. User ID in participants is not written; existing Space contacts are kept.
func TestParticipantsKeepOnlySpaceContacts(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, _, obs, saver, _ := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, nil, "fam1", "contactus/contacts/c_ada", map[string]any{"type": "person", "title": "Ada"})
	putRecord(t, db, obs, "fam1", "calendarius/happenings/h1", map[string]any{
		"title":          "Lesson",
		"participantIDs": []any{"c_ada", "u_secret_login_999", "c_deleted"},
	})

	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got, ok := repo.file("sneat/spaces/fam1/calendarius/happenings/h1.yaml")
	if !ok {
		t.Fatal("happening file missing")
	}
	if !strings.Contains(got, "- c_ada") {
		t.Fatalf("expected existing contact c_ada in:\n%s", got)
	}
	if strings.Contains(got, "u_secret_login_999") || strings.Contains(got, "c_deleted") {
		t.Fatalf("non-contact participant leaked into YAML:\n%s", got)
	}
}

// 14. Each error's delay, grant status transitions, recovery, and requeue failure.
func TestErrorDelaysGrantUpdatesAndRecovery(t *testing.T) {
	// RateLimitError: requeues after WaitAfter, same Attempt, not a failure (grant stays active).
	t.Run("rate_limit", func(t *testing.T) {
		repo := newFakeRepo(42, 1001)
		repo.headErr = &save4ovdb.RateLimitError{WaitAfter: 73 * time.Second, Secondary: true}
		db, q, obs, saver, _ := newTestHarness(t, repo)
		putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
		})
		putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
		q.items = nil

		if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Attempt: 2}); err != nil {
			t.Fatalf("Run: %v", err)
		}
		got := q.snapshot()
		if len(got) != 1 || got[0].delay != 73*time.Second || got[0].task.Attempt != 2 {
			t.Fatalf("rate limit requeue = %+v", got)
		}
		if g := getGrant(t, db, "fam1"); g.Status != dbo4ovdb.GitHubGrantStatusActive || g.LastFailure != "" {
			t.Fatalf("rate limit must not mark grant broken: %+v", g)
		}
	})

	// Token minting 403 rate limit must NOT mark grant broken and must requeue after WaitAfter.
	t.Run("token_rate_limit", func(t *testing.T) {
		repo := newFakeRepo(42, 1001)
		repo.headErr = fmt.Errorf("obtain github token: %w", &token4ovdb.InstallationTokenError{
			StatusCode: http.StatusForbidden, InstallationID: 77, RateLimited: true, WaitAfter: 45 * time.Second,
		})
		db, q, obs, saver, _ := newTestHarness(t, repo)
		putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
		})
		putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
		q.items = nil

		if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
			t.Fatalf("Run: %v", err)
		}
		got := q.snapshot()
		if len(got) != 1 || got[0].delay != 45*time.Second {
			t.Fatalf("token rate limit requeue = %+v", got)
		}
		if g := getGrant(t, db, "fam1"); g.Status != dbo4ovdb.GitHubGrantStatusActive {
			t.Fatalf("token rate limit must not mark grant broken: %+v", g)
		}
	})

	// ErrNoAccess (including revoked token mint), ErrArchived, ErrProtected, unknown error: backoff 30s..1h.
	wantDelays := []time.Duration{
		30 * time.Second,
		1 * time.Minute,
		2 * time.Minute,
		4 * time.Minute,
		8 * time.Minute,
		16 * time.Minute,
		32 * time.Minute,
		1 * time.Hour,
		1 * time.Hour,
	}
	for attempt, want := range wantDelays {
		if got := retryDelay(attempt); got != want {
			t.Errorf("retryDelay(%d) = %v, want %v", attempt, got, want)
		}
	}
	if got := retryDelay(-1); got != 30*time.Second {
		t.Errorf("retryDelay(-1) = %v, want 30s", got)
	}

	for _, tc := range []struct {
		name        string
		setup       func(*fakeRepo)
		wantStatus  string
		wantFailure string
	}{
		{"no_access", func(r *fakeRepo) { r.noAccess = true }, dbo4ovdb.GitHubGrantStatusBroken, dbo4ovdb.GitHubGrantFailureNoAccess},
		{"token_revoked", func(r *fakeRepo) {
			r.headErr = fmt.Errorf("obtain github token: %w", &token4ovdb.InstallationTokenError{StatusCode: http.StatusNotFound, InstallationID: 77})
		}, dbo4ovdb.GitHubGrantStatusBroken, dbo4ovdb.GitHubGrantFailureNoAccess},
		{"archived", func(r *fakeRepo) { r.archived = true }, dbo4ovdb.GitHubGrantStatusBroken, dbo4ovdb.GitHubGrantFailureArchived},
		{"protected", func(r *fakeRepo) { r.protected = true }, dbo4ovdb.GitHubGrantStatusBroken, dbo4ovdb.GitHubGrantFailureProtected},
		{"unknown", func(r *fakeRepo) { r.headErr = errors.New("http 502 bad gateway") }, dbo4ovdb.GitHubGrantStatusActive, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeRepo(42, 1001)
			tc.setup(repo)
			db, q, obs, saver, now := newTestHarness(t, repo)
			putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
				Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			})
			putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
			putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
			q.items = nil

			if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Attempt: 2}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			got := q.snapshot()
			if len(got) != 1 || got[0].delay != 2*time.Minute || got[0].task.Attempt != 3 {
				t.Fatalf("requeue = %+v, want delay=2m attempt=3", got)
			}
			g := getGrant(t, db, "fam1")
			if g.Status != tc.wantStatus || g.LastFailure != tc.wantFailure || !g.AutoSave {
				t.Fatalf("grant = %+v, want status=%s failure=%s autoSave=true", g, tc.wantStatus, tc.wantFailure)
			}

			// Recovery: once GitHub succeeds, grant flips back to active and LastFailure is cleared.
			repo.noAccess, repo.archived, repo.protected, repo.headErr = false, false, false, nil
			*now = now.Add(5 * time.Minute)
			if err := saver.Run(context.Background(), got[0].task); err != nil {
				t.Fatalf("recovery Run: %v", err)
			}
			g = getGrant(t, db, "fam1")
			if g.Status != dbo4ovdb.GitHubGrantStatusActive || g.LastFailure != "" || g.LastCommit == "" || !g.LastSavedAt.Equal(*now) {
				t.Fatalf("recovered grant = %+v", g)
			}
		})
	}

	// Requeue failure must return the error so the queue retries the task.
	t.Run("requeue_failure_returns_error", func(t *testing.T) {
		repo := newFakeRepo(42, 1001)
		repo.headErr = errors.New("boom")
		db, q, obs, saver, _ := newTestHarness(t, repo)
		putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
		})
		putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
		q.items = nil
		q.failN = 1
		q.failErr = errors.New("cloud tasks down")

		if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); !errors.Is(err, q.failErr) {
			t.Fatalf("expected queue error returned, got: %v", err)
		}
	})
}

// >200 records in one transaction writes a single "*" pending record, which triggers a full run and clears "*".
func TestOver200RecordsWritesWildcardAndTriggersFullRun(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, obs, saver, _ := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, nil, "fam1", "listus/lists/l0", map[string]any{"type": "buy", "title": "L0"})

	keys := make([]*record.Key, MaxPendingPerTx+1)
	for i := range keys {
		k, _ := recordKeyForPath("fam1", fmt.Sprintf("listus/lists/item-%d", i))
		keys[i] = k
	}
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return obs.BeforeCommit(ctx, db, tx, keys)
	}); err != nil {
		t.Fatalf("BeforeCommit >200: %v", err)
	}
	pending := listPending(t, db, "fam1")
	if len(pending) != 1 || pending[0].Path != WildcardPath {
		t.Fatalf("expected single '*' pending record, got %+v", pending)
	}

	// Normal task sees "*" and runs full save, clearing "*".
	q.items = nil
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok := repo.file("sneat/README.md"); !ok {
		t.Fatal("expected full run from '*' to write README.md")
	}
	if _, ok := repo.file("sneat/spaces/fam1/listus/lists/l0.yaml"); !ok {
		t.Fatal("expected full run from '*' to write l0.yaml")
	}
	if pending := listPending(t, db, "fam1"); len(pending) != 0 {
		t.Fatalf("expected '*' cleared after full run, got %+v", pending)
	}
}

// End-to-end test of NewGitHubCommitterFactory verifying token minted by repository ID with contents:write + metadata:read.
func TestNewGitHubCommitterFactory_UsesRepoIDToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})

	var sawRepoIDToken bool
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/77/access_tokens":
				var body struct {
					Repositories  []string          `json:"repositories"`
					RepositoryIDs []int64           `json:"repository_ids"`
					Permissions   map[string]string `json:"permissions"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if len(body.Repositories) == 0 && len(body.RepositoryIDs) == 1 && body.RepositoryIDs[0] == 42 &&
					body.Permissions["contents"] == "write" && body.Permissions["metadata"] == "read" && len(body.Permissions) == 2 {
					sawRepoIDToken = true
				}
				rec.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"token":      "ghs_scoped",
					"expires_at": baseNow.Add(time.Hour),
				})
			case r.Method == http.MethodGet && r.URL.Path == "/repositories/42":
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"id": 42, "name": "vault", "private": true, "default_branch": "main",
					"owner": map[string]any{"id": 1001, "login": "alice"},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/repos/alice/vault/git/ref/heads/main":
				rec.WriteHeader(http.StatusConflict)
				_, _ = rec.WriteString(`{"message":"Git Repository is empty."}`)
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				rec.WriteHeader(http.StatusNotFound)
			}
			resp := rec.Result()
			resp.Request = r
			return resp, nil
		}),
	}
	minter, err := token4ovdb.NewMinter("4209800", pemBytes,
		token4ovdb.WithAPIBaseURL("https://api.github.test"),
		token4ovdb.WithHTTPClient(httpClient),
		token4ovdb.WithNow(func() time.Time { return baseNow }),
	)
	if err != nil {
		t.Fatal(err)
	}
	factory := NewGitHubCommitterFactory(minter, httpClient,
		save4ovdb.WithAPIBaseURL("https://api.github.test"),
		save4ovdb.WithNow(func() time.Time { return baseNow }),
	)
	committer, err := factory(context.Background(), &dbo4ovdb.GitHubGrantDbo{
		InstallationID: 77, RepositoryID: 42, OwnerID: 1001,
	})
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	head, err := committer.Head(context.Background())
	if err != nil || !head.Empty {
		t.Fatalf("Head = (%+v, %v)", head, err)
	}
	if !sawRepoIDToken {
		t.Fatal("expected token minted by repository_ids=[42] with contents:write and metadata:read")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// Part 0a: broken grant + normal Attempt 0 tries once and does not requeue on
// no_access, archived, or protected; Attempt > 0 and Full runs still requeue.
func TestBrokenGrantNormalAttempt0DoesNotMultiplyRetryChains(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeRepo)
	}{
		{"no_access", func(r *fakeRepo) { r.noAccess = true }},
		{"token_revoked", func(r *fakeRepo) {
			r.headErr = fmt.Errorf("obtain github token: %w", &token4ovdb.InstallationTokenError{StatusCode: http.StatusNotFound, InstallationID: 77})
		}},
		{"archived", func(r *fakeRepo) { r.archived = true }},
		{"protected", func(r *fakeRepo) { r.protected = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeRepo(42, 1001)
			tc.setup(repo)
			db, q, obs, saver, _ := newTestHarness(t, repo)
			putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
				Status: dbo4ovdb.GitHubGrantStatusBroken, LastFailure: dbo4ovdb.GitHubGrantFailureNoAccess,
				AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			})
			putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
			q.items = nil

			var headCalls atomic.Int32
			repo.onHead = func() { headCalls.Add(1) }

			// Normal task with Attempt 0: tries once, does NOT requeue.
			if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Attempt: 0}); err != nil {
				t.Fatalf("Run Attempt 0: %v", err)
			}
			if headCalls.Load() != 1 {
				t.Fatalf("expected 1 Head attempt, got %d", headCalls.Load())
			}
			if got := q.snapshot(); len(got) != 0 {
				t.Fatalf("normal Attempt 0 on already-broken grant must not requeue, got %+v", got)
			}

			// Normal task with Attempt 1 (existing retry chain): MUST requeue.
			if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Attempt: 1}); err != nil {
				t.Fatalf("Run Attempt 1: %v", err)
			}
			if got := q.snapshot(); len(got) != 1 || got[0].task.Attempt != 2 {
				t.Fatalf("normal Attempt 1 must keep retry chain alive, got %+v", got)
			}

			// Full task with Attempt 0: MUST requeue.
			q.items = nil
			if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true, Attempt: 0}); err != nil {
				t.Fatalf("Run Full Attempt 0: %v", err)
			}
			if got := q.snapshot(); len(got) != 1 || !got[0].task.Full || got[0].task.Attempt != 1 {
				t.Fatalf("Full Attempt 0 must requeue, got %+v", got)
			}
		})
	}
}

// Part 0b: rate limit wait must never be below 10 seconds.
func TestRateLimitWaitMinimumTenSeconds(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"zero_wait", &save4ovdb.RateLimitError{WaitAfter: 0}, 10 * time.Second},
		{"short_wait", &save4ovdb.RateLimitError{WaitAfter: 3 * time.Second}, 10 * time.Second},
		{"negative_wait", &save4ovdb.RateLimitError{WaitAfter: -5 * time.Second}, 10 * time.Second},
		{"token_short_wait", fmt.Errorf("tok: %w", &token4ovdb.InstallationTokenError{StatusCode: http.StatusForbidden, RateLimited: true, WaitAfter: 2 * time.Second}), 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeRepo(42, 1001)
			repo.headErr = tc.err
			db, q, obs, saver, _ := newTestHarness(t, repo)
			putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
				Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			})
			putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
			q.items = nil

			if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			got := q.snapshot()
			if len(got) != 1 || got[0].delay != tc.want {
				t.Fatalf("requeue = %+v, want delay %v", got, tc.want)
			}
		})
	}
}

// readCountingDB counts every Get and every record returned by a query, and
// tracks operation order to assert Head -> pending -> records -> Commit.
type readCountingDB struct {
	dal.DB
	gets      atomic.Int64
	queryRecs atomic.Int64
	mu        sync.Mutex
	events    []string
}

func (c *readCountingDB) recordEvent(e string) {
	c.mu.Lock()
	c.events = append(c.events, e)
	c.mu.Unlock()
}

func (c *readCountingDB) Get(ctx context.Context, r record.Record) error {
	c.gets.Add(1)
	if r.Key() != nil {
		c.recordEvent("get:" + r.Key().Collection())
	}
	return c.DB.Get(ctx, r)
}

func (c *readCountingDB) ExecuteQueryToRecordsReader(ctx context.Context, q dal.Query) (dal.RecordsReader, error) {
	if sq, ok := q.(dal.StructuredQuery); ok && sq.From() != nil {
		c.recordEvent("query:" + sq.From().Base().Name())
	}
	reader, err := c.DB.ExecuteQueryToRecordsReader(ctx, q)
	if err != nil {
		return nil, err
	}
	return &countingRecordsReader{RecordsReader: reader, counter: &c.queryRecs}, nil
}

type countingRecordsReader struct {
	dal.RecordsReader
	counter *atomic.Int64
}

func (r *countingRecordsReader) Next() (record.Record, error) {
	rec, err := r.RecordsReader.Next()
	if err == nil {
		r.counter.Add(1)
	}
	return rec, err
}

// Part 0c: Full run reads each record once (not keys + pending + Get) and reads
// pending once per batch (at most 401); >401 leaves overflow for a normal run.
func TestFullRunReadCostFor300RecordsAndOver401Pending(t *testing.T) {
	t.Run("300_records_read_count_and_order", func(t *testing.T) {
		repo := newFakeRepo(42, 1001)
		baseDB := sneatcoretesting.NewInMemoryTestDB()
		cdb := &readCountingDB{DB: baseDB}
		q := &fakeQueue{}
		now := baseNow

		putGrant(t, baseDB, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
		})
		putRecord(t, baseDB, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
		for i := range 60 {
			putRecord(t, baseDB, nil, "fam1", fmt.Sprintf("contactus/contacts/c%03d", i), map[string]any{"type": "person", "title": fmt.Sprintf("C%d", i)})
			putRecord(t, baseDB, nil, "fam1", fmt.Sprintf("calendarius/happenings/h%03d", i), map[string]any{"title": fmt.Sprintf("H%d", i)})
			putRecord(t, baseDB, nil, "fam1", fmt.Sprintf("calendarius/days/2026-01-%02d", i+1), map[string]any{"eventIDs": []any{"h001"}})
			putRecord(t, baseDB, nil, "fam1", fmt.Sprintf("assetus/assets/a%03d", i), map[string]any{"name": fmt.Sprintf("A%d", i)})
			putRecord(t, baseDB, nil, "fam1", fmt.Sprintf("listus/lists/l%03d", i), map[string]any{"type": "buy", "title": fmt.Sprintf("L%d", i)})
		}

		repo.onHead = func() { cdb.recordEvent("head") }
		repo.onCommit = func() { cdb.recordEvent("commit") }

		saver, err := NewSaver(SaverConfig{
			GetDB: func(context.Context) (dal.DB, error) { return cdb, nil },
			Queue: q,
			CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
				return repo.committerFor(g.OwnerID), nil
			},
			Clock: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}

		if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
			t.Fatalf("full run: %v", err)
		}
		// 300 records + space.yaml + sneat/README.md = 302 files.
		if got := len(repo.allPaths()); got != 302 {
			t.Fatalf("committed files = %d, want 302", got)
		}
		// Reads: 300 from collection queries + <=5 Gets (grant, space, ownership check).
		totalReads := cdb.gets.Load() + cdb.queryRecs.Load()
		if cdb.gets.Load() > 5 || cdb.queryRecs.Load() != 300 || totalReads > 310 {
			t.Fatalf("unexpected read cost for 300 records: gets=%d queryRecs=%d total=%d (want gets<=5, queryRecs=300)",
				cdb.gets.Load(), cdb.queryRecs.Load(), totalReads)
		}
		// Verify strict order: head -> query:githubPending -> record queries -> commit.
		headIdx, pendingIdx, firstCollIdx, commitIdx := -1, -1, -1, -1
		for i, ev := range cdb.events {
			switch {
			case ev == "head" && headIdx < 0:
				headIdx = i
			case ev == "query:"+PendingCollection && pendingIdx < 0:
				pendingIdx = i
			case strings.HasPrefix(ev, "query:") && ev != "query:"+PendingCollection && firstCollIdx < 0:
				firstCollIdx = i
			case ev == "commit" && commitIdx < 0:
				commitIdx = i
			}
		}
		if headIdx < 0 || headIdx >= pendingIdx || pendingIdx >= firstCollIdx || firstCollIdx >= commitIdx {
			t.Fatalf("unexpected order head=%d pending=%d coll=%d commit=%d events=%v",
				headIdx, pendingIdx, firstCollIdx, commitIdx, cdb.events)
		}
	})

	t.Run("over_401_pending_leaves_rest_and_queues_normal_run", func(t *testing.T) {
		repo := newFakeRepo(42, 1001)
		baseDB := sneatcoretesting.NewInMemoryTestDB()
		cdb := &readCountingDB{DB: baseDB}
		q := &fakeQueue{}
		now := baseNow

		putGrant(t, baseDB, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
		})
		putRecord(t, baseDB, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
		putRecord(t, baseDB, nil, "fam1", "listus/lists/l1", map[string]any{"type": "buy", "title": "L1"})
		// Write 405 waiting records directly.
		for i := range 405 {
			p := fmt.Sprintf("listus/lists/p%03d", i)
			if err := baseDB.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
				return tx.Set(ctx, record.NewRecordWithData(PendingKey("fam1", p), &PendingRecord{
					Path: p, Version: fmt.Sprintf("v-%d", i), ChangedAt: now,
				}))
			}); err != nil {
				t.Fatal(err)
			}
		}

		saver, _ := NewSaver(SaverConfig{
			GetDB: func(context.Context) (dal.DB, error) { return cdb, nil },
			Queue: q,
			CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
				return repo.committerFor(g.OwnerID), nil
			},
			Clock: func() time.Time { return now },
		})
		if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
			t.Fatalf("full run: %v", err)
		}
		// At most 401 waiting records + 1 list record + 1 check for what is left.
		if cdb.queryRecs.Load() > 403 {
			t.Fatalf("expected at most 401 pending + 1 list read + 1 check, got %d", cdb.queryRecs.Load())
		}
		// Full run must queue a normal run at its end for unread pending records.
		got := q.snapshot()
		if len(got) != 1 || got[0].task.Full || got[0].delay != NormalEnqueueDelay {
			t.Fatalf("expected follow-up normal run for >401 pending, got %+v", got)
		}
	})
}

// Part 0d: At most one commit every 10 seconds for a Space; LastSavedAt updates
// only when a commit was made or nothing needed to change after a full run.
func TestNormalRunCommitThrottle10SecondsAndLastSavedAt(t *testing.T) {
	t.Run("throttle_requeues_for_remaining_time_and_does_nothing_else", func(t *testing.T) {
		repo := newFakeRepo(42, 1001)
		db, q, obs, saver, now := newTestHarness(t, repo)
		putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			LastSavedAt: now.Add(-3 * time.Second),
		})
		putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
		q.items = nil

		var headCalls atomic.Int32
		repo.onHead = func() { headCalls.Add(1) }

		if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Attempt: 1}); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if headCalls.Load() != 0 {
			t.Fatalf("throttled run must not call Head, got %d calls", headCalls.Load())
		}
		got := q.snapshot()
		if len(got) != 1 || got[0].delay != 7*time.Second || got[0].task.Attempt != 1 {
			t.Fatalf("requeue = %+v, want delay=7s attempt=1", got)
		}

		// Future clock skew: wait capped at 10s.
		putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			LastSavedAt: now.Add(2 * time.Second),
		})
		q.items = nil
		if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
			t.Fatalf("Run skew: %v", err)
		}
		if got := q.snapshot(); len(got) != 1 || got[0].delay != 10*time.Second {
			t.Fatalf("skew requeue = %+v, want delay=10s", got)
		}

		// Exactly 10 seconds elapsed -> proceeds and commits.
		putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			LastSavedAt: now.Add(-10 * time.Second),
		})
		q.items = nil
		if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
			t.Fatalf("Run at 10s: %v", err)
		}
		if headCalls.Load() != 1 {
			t.Fatalf("expected 1 Head call after 10s, got %d", headCalls.Load())
		}
	})

	t.Run("lastSavedAt_only_changes_on_commit_or_finished_full_run", func(t *testing.T) {
		repo := newFakeRepo(42, 1001)
		db, _, obs, saver, now := newTestHarness(t, repo)
		origSaved := baseNow.Add(-1 * time.Hour)
		putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			LastSavedAt: origSaved, LastCommit: "old-sha",
		})
		// Short-lived record created and deleted before normal save -> changed=false.
		putRecord(t, db, obs, "fam1", "listus/lists/tmp", map[string]any{"title": "Tmp"})
		deleteRecord(t, db, obs, "fam1", "listus/lists/tmp")

		if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
			t.Fatalf("normal no-op run: %v", err)
		}
		g := getGrant(t, db, "fam1")
		if !g.LastSavedAt.Equal(origSaved) || g.LastCommit != "old-sha" {
			t.Fatalf("normal no-op run must not change LastSavedAt: %+v", g)
		}

		// Full run where nothing needs to change -> LastSavedAt DOES update.
		putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
		if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
			t.Fatalf("first full run: %v", err)
		}
		firstCommit := getGrant(t, db, "fam1").LastCommit
		*now = now.Add(5 * time.Minute)
		if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
			t.Fatalf("second no-op full run: %v", err)
		}
		g = getGrant(t, db, "fam1")
		if !g.LastSavedAt.Equal(*now) || g.LastCommit != firstCommit {
			t.Fatalf("no-op full run must update LastSavedAt and keep LastCommit: %+v", g)
		}
	})
}

type ctxCapturingQueue struct {
	mu       sync.Mutex
	failNext bool
	calls    []struct {
		err      error
		deadline time.Time
		hasDL    bool
	}
}

func (q *ctxCapturingQueue) Enqueue(ctx context.Context, _ Task, _ time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	dl, ok := ctx.Deadline()
	q.calls = append(q.calls, struct {
		err      error
		deadline time.Time
		hasDL    bool
	}{err: ctx.Err(), deadline: dl, hasDL: ok})
	if q.failNext {
		q.failNext = false
		return errors.New("enqueue failed")
	}
	return nil
}

// Part 0e: Observer gives each Enqueue at most 3 seconds, and AfterCommit uses context.WithoutCancel.
func TestObserverEnqueueTimeoutAndAfterCommitWithoutCancel(t *testing.T) {
	db := sneatcoretesting.NewInMemoryTestDB()
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	q := &ctxCapturingQueue{failNext: true}
	obs, err := NewObserver(ObserverConfig{
		Queue:      q,
		Clock:      func() time.Time { return baseNow },
		VersionGen: seqVersions(),
	})
	if err != nil {
		t.Fatal(err)
	}
	k, _ := recordKeyForPath("fam1", "listus/lists/l1")
	keys := []*record.Key{k}
	before := time.Now()
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return obs.BeforeCommit(ctx, db, tx, keys)
	}); err != nil {
		t.Fatalf("BeforeCommit: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	obs.AfterCommit(canceledCtx, keys)
	after := time.Now()

	if len(q.calls) != 2 {
		t.Fatalf("expected 2 Enqueue calls (BeforeCommit + AfterCommit), got %d", len(q.calls))
	}
	for i, c := range q.calls {
		if c.err != nil {
			t.Errorf("call %d had canceled ctx: %v", i, c.err)
		}
		if !c.hasDL || c.deadline.Before(before) || c.deadline.After(after.Add(3*time.Second+500*time.Millisecond)) {
			t.Errorf("call %d deadline = (%v, %v), want within 3s", i, c.deadline, c.hasDL)
		}
	}
}

func TestTaskJSONSessionField(t *testing.T) {
	b, err := json.Marshal(Task{Session: "sess-1"})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"session":"sess-1"}` {
		t.Fatalf("session task json = %s, want %s", b, `{"session":"sess-1"}`)
	}
	var decoded Task
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Session != "sess-1" || decoded.SpaceID != "" {
		t.Fatalf("decoded = %+v", decoded)
	}

	bSpace, err := json.Marshal(Task{SpaceID: "fam1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bSpace), "session") {
		t.Fatalf("space task json must omit empty session: %s", bSpace)
	}
}

// The marker written on connecting makes a normal run save everything. While that
// fails, retries stay normal runs, so they end cheaply once one of them succeeds.
func TestWildcardRunSavesEverythingAndRetriesAsNormalRun(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, _, saver, now := newTestHarness(t, repo)
	putNeverSavedGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, nil, "fam1", "listus/lists/old", map[string]any{"title": "Old"})
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, record.NewRecordWithData(PendingKey("fam1", WildcardPath), &PendingRecord{Path: WildcardPath, Version: "v", ChangedAt: baseNow}))
	}); err != nil {
		t.Fatal(err)
	}

	repo.headErr = errors.New("GitHub is down")
	for range 3 {
		if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
			t.Fatal(err)
		}
	}
	retries := q.snapshot()
	if len(retries) != 3 {
		t.Fatalf("queued %+v, want 3 retries", retries)
	}
	repo.headErr = nil
	q.items = nil
	for _, it := range retries {
		if it.task.Full || it.task.Attempt != 1 {
			t.Fatalf("retry = %+v, want a normal run", it.task)
		}
		*now = now.Add(minCommitInterval)
		if err := saver.Run(context.Background(), it.task); err != nil {
			t.Fatal(err)
		}
		if pending := listPending(t, db, "fam1"); len(pending) != 0 {
			t.Fatalf("the marker is still there: %+v", pending)
		}
		repo.onHead = func() { t.Error("nothing waits any more, so GitHub must not be called") }
	}
	if _, ok := repo.file("sneat/spaces/fam1/listus/lists/old.yaml"); !ok {
		t.Fatalf("the record from before connecting was not saved: %v", repo.allPaths())
	}
	if got := len(repo.allMessages()); got != 1 {
		t.Fatalf("commits = %d, want 1", got)
	}
	if got := q.snapshot(); len(got) != 0 {
		t.Fatalf("queued %+v, want nothing", got)
	}
}

// More records can wait than one batch reads. The marker must still be found and
// removed, or it would start full saves for ever.
func TestWildcardIsRemovedBehindManyWaitingRecords(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, _, saver, now := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	star := PendingKey("fam1", WildcardPath)
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		// Records deleted long ago whose markers all sort before the wildcard.
		for i, before := 0, 0; before <= maxFullPendingReads; i++ {
			path := fmt.Sprintf("listus/lists/gone%05d", i)
			key := PendingKey("fam1", path)
			if key.ID.(string) >= star.ID.(string) {
				continue
			}
			before++
			if err := tx.Set(ctx, record.NewRecordWithData(key, &PendingRecord{Path: path, Version: "v", ChangedAt: baseNow})); err != nil {
				return err
			}
		}
		return tx.Set(ctx, record.NewRecordWithData(star, &PendingRecord{Path: WildcardPath, Version: "star", ChangedAt: baseNow}))
	}); err != nil {
		t.Fatal(err)
	}
	task := Task{SpaceID: "fam1"}
	for runs := 1; ; runs++ {
		if runs > 10 {
			t.Fatal("saving does not end")
		}
		if err := saver.Run(context.Background(), task); err != nil {
			t.Fatal(err)
		}
		next, ok := q.pop()
		if !ok {
			break
		}
		task = next.task
		*now = now.Add(minCommitInterval)
	}
	if pending := listPending(t, db, "fam1"); len(pending) != 0 {
		t.Fatalf("%d records still wait", len(pending))
	}
}

// A normal run with nothing waiting must end before it calls GitHub.
func TestNormalRunWithNothingWaitingDoesNotCallGitHub(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, _, saver, _ := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	repo.onHead = func() { t.Error("Head must not be called") }
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatal(err)
	}
	if got := q.snapshot(); len(got) != 0 {
		t.Fatalf("queued %+v, want nothing", got)
	}
}

// The final clean-up reads the record behind each file, so those reads must be
// spread over batches too, and a file without a record must still be deleted.
func TestFullRunCleanupReadsAreLimitedPerBatch(t *testing.T) {
	const batch, records = 5, 23
	repo := newFakeRepo(42, 1001)
	repo.files["sneat/spaces/fam1/listus/lists/zz_gone.yaml"] = "deleted record"
	baseDB := sneatcoretesting.NewInMemoryTestDB()
	cdb := &readCountingDB{DB: baseDB}
	q := &fakeQueue{}
	putGrant(t, baseDB, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, baseDB, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	for i := range records {
		putRecord(t, baseDB, nil, "fam1", fmt.Sprintf("listus/lists/l%03d", i), map[string]any{"title": "L"})
	}
	saver, err := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return cdb, nil },
		Queue: q,
		CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			return repo.committerFor(g.OwnerID), nil
		},
		Clock:     func() time.Time { return baseNow },
		BatchSize: batch,
	})
	if err != nil {
		t.Fatal(err)
	}
	task := Task{SpaceID: "fam1", Full: true}
	for runs := 1; ; runs++ {
		if runs > 30 {
			t.Fatal("the full save does not end")
		}
		before := cdb.gets.Load()
		if err := saver.Run(context.Background(), task); err != nil {
			t.Fatal(err)
		}
		// Besides the clean-up: the connection (up to 3 times) and the Space.
		if reads := cdb.gets.Load() - before; reads > batch+4 {
			t.Fatalf("run %d read %d records one by one, want at most %d", runs, reads, batch+4)
		}
		next, ok := q.pop()
		if !ok {
			break
		}
		task = next.task
	}
	if _, ok := repo.file("sneat/spaces/fam1/listus/lists/zz_gone.yaml"); ok {
		t.Fatal("the file of a deleted record is still there")
	}
	// All records, the Space and README.
	if got := len(repo.allPaths()); got != records+2 {
		t.Fatalf("files = %d, want %d", got, records+2)
	}
}

func putMarkers(t *testing.T, db dal.DB, spaceID string, paths ...string) {
	t.Helper()
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		for _, p := range paths {
			if err := tx.Set(ctx, record.NewRecordWithData(PendingKey(spaceID, p), &PendingRecord{Path: p, Version: "v", ChangedAt: baseNow})); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A record created and deleted before a full save leaves only its waiting marker.
// The full save meets neither a record nor a file, so a normal run must follow.
func TestFullRunQueuesNormalRunForLeftoverMarkers(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, _, saver, now := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putMarkers(t, db, "fam1", WildcardPath, "listus/lists/short_lived")
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
		t.Fatal(err)
	}
	next, ok := q.pop()
	if !ok || next.task.Full {
		t.Fatalf("next = (%+v, %v), want a normal run", next, ok)
	}
	*now = now.Add(next.delay)
	if err := saver.Run(context.Background(), next.task); err != nil {
		t.Fatal(err)
	}
	if pending, queued := listPending(t, db, "fam1"), q.snapshot(); len(pending) != 0 || len(queued) != 0 {
		t.Fatalf("waiting = %+v, queued = %+v, want nothing", pending, queued)
	}
}

// When queueing the retry fails, the queue repeats the same task. It must not
// find the grant already broken and end the only chain there is.
func TestRetryChainSurvivesQueueFailure(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	repo.noAccess = true
	db, q, obs, saver, _ := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
	q.items = nil
	q.failN = 1
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err == nil {
		t.Fatal("the queue must learn that the task failed")
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatal(err)
	}
	if got := q.snapshot(); len(got) != 1 || got[0].task.Attempt != 1 {
		t.Fatalf("queued = %+v, want one retry", got)
	}
	if g := getGrant(t, db, "fam1"); g.Status != dbo4ovdb.GitHubGrantStatusBroken || g.LastFailure != dbo4ovdb.GitHubGrantFailureNoAccess {
		t.Fatalf("grant = %+v", g)
	}
}

// Runs that find nothing waiting end even right after a commit, or they would
// queue themselves again for as long as people keep changing things.
func TestRunWithNothingWaitingEndsWithinCommitInterval(t *testing.T) {
	db, q, _, saver, now := newTestHarness(t, newFakeRepo(42, 1001))
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
		LastSavedAt: now.Add(-time.Second),
	})
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatal(err)
	}
	if got := q.snapshot(); len(got) != 0 {
		t.Fatalf("queued = %+v, want nothing", got)
	}
}

// markerOnListDB writes the marker for the whole Space just before the second
// list of waiting records is read: after the run has started, before it saves.
type markerOnListDB struct {
	dal.DB
	lists int
	write func()
}

func (d *markerOnListDB) ExecuteQueryToRecordsReader(ctx context.Context, q dal.Query) (dal.RecordsReader, error) {
	if d.lists++; d.lists == 2 {
		d.write()
	}
	return d.DB.ExecuteQueryToRecordsReader(ctx, q)
}

func TestMarkerWrittenDuringNormalRunStillSavesEverything(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, obs, _, now := newTestHarness(t, repo)
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	putRecord(t, db, nil, "fam1", "listus/lists/old", map[string]any{"title": "Old"})
	putRecord(t, db, obs, "fam1", "listus/lists/new", map[string]any{"title": "New"})
	q.items = nil
	racing := &markerOnListDB{DB: db, write: func() { putMarkers(t, db, "fam1", WildcardPath) }}
	saver, err := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return racing, nil },
		Queue: q,
		CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			return repo.committerFor(g.OwnerID), nil
		},
		Clock: func() time.Time { return *now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := repo.file("sneat/spaces/fam1/listus/lists/old.yaml"); !ok {
		t.Fatalf("the marker was removed without saving everything: %v", repo.allPaths())
	}
}
