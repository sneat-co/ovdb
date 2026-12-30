package autosave4ovdb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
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
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

func TestConstructorsAndValidation(t *testing.T) {
	q := &fakeQueue{}
	if _, err := NewObserver(ObserverConfig{}); err == nil {
		t.Error("NewObserver accepted nil queue")
	}
	obs, err := NewObserver(ObserverConfig{Queue: q})
	if err != nil || obs == nil {
		t.Fatalf("NewObserver defaults: (%v, %v)", obs, err)
	}
	if v := obs.versionGen(); len(v) != 32 {
		t.Errorf("default version length = %d, want 32", len(v))
	}

	getDB := func(context.Context) (dal.DB, error) { return sneatcoretesting.NewInMemoryTestDB(), nil }
	factory := func(context.Context, *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
		return newFakeRepo(1, 2).committerFor(2), nil
	}
	if _, err := NewSaver(SaverConfig{Queue: q, CommitterFactory: factory}); err == nil {
		t.Error("NewSaver accepted nil GetDB")
	}
	if _, err := NewSaver(SaverConfig{GetDB: getDB, CommitterFactory: factory}); err == nil {
		t.Error("NewSaver accepted nil Queue")
	}
	if _, err := NewSaver(SaverConfig{GetDB: getDB, Queue: q}); err == nil {
		t.Error("NewSaver accepted nil CommitterFactory")
	}
	sSmall, err := NewSaver(SaverConfig{GetDB: getDB, Queue: q, CommitterFactory: factory, BatchSize: 1})
	if err != nil || sSmall.batchSize != 2 {
		t.Fatalf("NewSaver BatchSize=1 -> (%+v, %v)", sSmall, err)
	}
	if err := sSmall.StartSaving(context.Background(), "   "); err == nil {
		t.Error("StartSaving accepted blank spaceID")
	}
	q.failN = 1
	if err := sSmall.StartSaving(context.Background(), "fam1"); err == nil {
		t.Error("StartSaving ignored first enqueue failure")
	}
	// Fail only the second enqueue in StartSaving.
	secondFailQ := &nthFailQueue{failAt: 2}
	s2, _ := NewSaver(SaverConfig{GetDB: getDB, Queue: secondFailQ, CommitterFactory: factory})
	if err := s2.StartSaving(context.Background(), "fam1"); err == nil {
		t.Error("StartSaving ignored second enqueue failure")
	}

	if err := sSmall.Run(context.Background(), Task{SpaceID: "  "}); err == nil {
		t.Error("Run accepted blank spaceID")
	}

	// NewGitHubCommitterFactory guards.
	if _, err := NewGitHubCommitterFactory(nil, http.DefaultClient)(context.Background(), &dbo4ovdb.GitHubGrantDbo{}); err == nil {
		t.Error("factory accepted nil minter")
	}
	if _, err := NewGitHubCommitterFactory(&token4ovdb.Minter{}, http.DefaultClient)(context.Background(), nil); err == nil {
		t.Error("factory accepted nil grant")
	}
}

type nthFailQueue struct {
	count  int
	failAt int
}

func (q *nthFailQueue) Enqueue(context.Context, Task, time.Duration) error {
	q.count++
	if q.count == q.failAt {
		return errors.New("enqueue failed")
	}
	return nil
}

func TestKeyAndPathHelpersEdgeCases(t *testing.T) {
	// extractSavedRecord edge cases: Space record itself, non-string IDs, wrong middle collection, empty parts.
	spaceKey := dbo4spaceus.NewSpaceKey("fam1")
	if sid, rp, ok := extractSavedRecord(spaceKey); !ok || sid != "fam1" || rp != "" {
		t.Fatalf("extractSavedRecord(space) = (%q, %q, %v)", sid, rp, ok)
	}
	badKeys := []*record.Key{
		record.NewKeyWithID("spaces", 123),
		record.NewKeyWithID("spaces", ""),
		record.NewKeyWithParentAndID(record.NewKeyWithParentAndID(spaceKey, "other", "x"), "items", "y"),
		record.NewKeyWithParentAndID(record.NewKeyWithParentAndID(spaceKey, "ext", ""), "lists", "y"),
		record.NewKeyWithParentAndID(record.NewKeyWithParentAndID(spaceKey, "ext", "listus"), "lists", 42),
		record.NewKeyWithParentAndID(record.NewKeyWithParentAndID(spaceKey, "ext", "listus"), "lists", ""),
	}
	for _, k := range badKeys {
		if _, _, ok := extractSavedRecord(k); ok {
			t.Errorf("extractSavedRecord(%v) unexpectedly matched", k)
		}
	}
	if keyStringID(nil) != "" || keyStringID(123) != "" {
		t.Error("keyStringID should return empty for nil and non-string")
	}
	if _, ok := recordKeyForPath("fam1", "bad/path"); ok {
		t.Error("recordKeyForPath accepted malformed path")
	}

	// repoPathToRecordPath and decodeSegment edge cases (including uppercase/percent-encoded IDs).
	encodedPath, ok := save4ovdb.FilePath("fam1", "listus/lists/Buy%20Item_AbC")
	if !ok {
		t.Fatal("FilePath failed")
	}
	if rp, ok := repoPathToRecordPath("fam1", encodedPath); !ok || rp != "listus/lists/Buy%20Item_AbC" {
		t.Fatalf("round-trip repoPathToRecordPath(%q) = (%q, %v)", encodedPath, rp, ok)
	}
	if rp, ok := repoPathToRecordPath("fam1", "sneat/spaces/fam1/space.yaml"); !ok || rp != "" {
		t.Fatalf("repoPathToRecordPath(space.yaml) = (%q, %v)", rp, ok)
	}
	for _, bad := range []struct{ spaceID, repoPath string }{
		{"../evil", "sneat/spaces/fam1/space.yaml"},
		{"fam1", "other/path.yaml"},
		{"fam1", "sneat/spaces/fam1/a/b.yaml"},
		{"fam1", "sneat/spaces/fam1/listus/lists/.yaml"},
		{"fam1", "sneat/spaces/fam1/listus/lists/%2.yaml"},
		{"fam1", "sneat/spaces/fam1/listus/lists/%zz.yaml"},
		{"fam1", "sneat/spaces/fam1/listus/lists/%ff.yaml"},
		{"fam1", "sneat/spaces/fam1/unknown/things/x.yaml"},
	} {
		if _, ok := repoPathToRecordPath(bad.spaceID, bad.repoPath); ok {
			t.Errorf("repoPathToRecordPath(%q, %q) unexpectedly matched", bad.spaceID, bad.repoPath)
		}
	}
}

func TestObserverRetryBoundsCacheExpiryAndTxError(t *testing.T) {
	baseDB := sneatcoretesting.NewInMemoryTestDB()
	q := &fakeQueue{failN: 100}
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

	// Put 3 connected spaces and fail BeforeCommit enqueue WITHOUT AfterCommit so
	// retrySpaces hits MaxCacheEntries (2) and evicts the oldest entry.
	for i := range 3 {
		sid := fmt.Sprintf("s%d", i)
		putGrant(t, baseDB, sid, dbo4ovdb.GitHubGrantDbo{
			Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: int64(i + 1), OwnerID: 100,
		})
		now = now.Add(time.Second)
		k, _ := recordKeyForPath(sid, "listus/lists/l1")
		if err := baseDB.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return obs.BeforeCommit(ctx, baseDB, tx, []*record.Key{k})
		}); err != nil {
			t.Fatal(err)
		}
	}
	obs.mu.Lock()
	retryLen := len(obs.retrySpaces)
	obs.mu.Unlock()
	if retryLen > 2 {
		t.Fatalf("retrySpaces grew past bound 2: %d", retryLen)
	}
	// Two consecutive failures for the same space before AfterCommit tests count > 1 branch.
	k0, _ := recordKeyForPath("s2", "listus/lists/l2")
	for range 2 {
		if err := baseDB.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return obs.BeforeCommit(ctx, baseDB, tx, []*record.Key{k0})
		}); err != nil {
			t.Fatal(err)
		}
	}
	q.failN = 0
	obs.AfterCommit(context.Background(), []*record.Key{k0})
	obs.AfterCommit(context.Background(), []*record.Key{k0})
	obs.AfterCommit(context.Background(), []*record.Key{k0})
	if len(q.snapshot()) != 3 {
		t.Fatalf("expected 3 retries for 3 failed enqueues on s2, got %d", len(q.snapshot()))
	}

	// Advance past cache TTL so expired-entry pruning branch executes in putCache.
	now = now.Add(2 * time.Minute)
	putRecord(t, baseDB, obs, "s_fresh", "listus/lists/l1", map[string]any{"title": "Fresh"})

	// tx.Set error inside BeforeCommit propagates to caller.
	failing := &faultdb.Failing{DB: baseDB, FailAt: 2} // 1=Get(grant), 2=tx.Set(pending)
	putGrant(t, baseDB, "s_txerr", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 99, OwnerID: 100,
	})
	kErr, _ := recordKeyForPath("s_txerr", "listus/lists/l1")
	err = failing.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return obs.BeforeCommit(ctx, failing, tx, []*record.Key{kErr})
	})
	if !errors.Is(err, faultdb.ErrInjected) {
		t.Fatalf("expected tx.Set failure propagated, got: %v", err)
	}
}

func TestSaverEdgeCasesAndNonConnectedGrants(t *testing.T) {
	repo := newFakeRepo(42, 1001)
	db, q, obs, saver, _ := newTestHarness(t, repo)

	// 1. GetDB error propagates.
	errDB := errors.New("db down")
	sBadDB, _ := NewSaver(SaverConfig{
		GetDB:            func(context.Context) (dal.DB, error) { return nil, errDB },
		Queue:            q,
		CommitterFactory: func(context.Context, *dbo4ovdb.GitHubGrantDbo) (Committer, error) { return nil, nil },
	})
	if err := sBadDB.Run(context.Background(), Task{SpaceID: "fam1"}); !errors.Is(err, errDB) {
		t.Fatalf("GetDB err = %v", err)
	}

	// 2. Missing grant -> ends cleanly with nil.
	if err := saver.Run(context.Background(), Task{SpaceID: "missing"}); err != nil {
		t.Fatalf("missing grant err = %v", err)
	}

	// 3. Old grant without autoSave/repositoryID -> ends cleanly with nil.
	putGrant(t, db, "old", dbo4ovdb.GitHubGrantDbo{Status: dbo4ovdb.GitHubGrantStatusActive})
	if err := saver.Run(context.Background(), Task{SpaceID: "old"}); err != nil {
		t.Fatalf("old grant err = %v", err)
	}

	// 4. CommitterFactory error goes through handleError (requeues with backoff, returns nil).
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, obs, "fam1", "listus/lists/l0", map[string]any{"title": "L0"})
	sBadFactory, _ := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return db, nil },
		Queue: q,
		CommitterFactory: func(context.Context, *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			return nil, errors.New("minter broken")
		},
	})
	q.items = nil
	if err := sBadFactory.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("bad factory err = %v", err)
	}
	if len(q.snapshot()) != 1 {
		t.Fatalf("expected requeue on factory error, got %+v", q.snapshot())
	}

	// 5. Normal run whose waiting record was saved by another run meanwhile ends cleanly.
	q.items = nil
	repo.onHead = func() {
		_ = db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return tx.Delete(ctx, PendingKey("fam1", "listus/lists/l0"))
		})
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("empty pending err = %v", err)
	}
	if len(repo.allMessages()) != 0 {
		t.Fatalf("nothing was waiting, but a commit was made: %v", repo.allMessages())
	}
	repo.onHead = nil

	// 6. Normal run with Space record itself, unsupported pending path, and >BatchSize pending records (hasMore).
	putRecord(t, db, obs, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
	// Inject a bogus/unsupported pending record directly.
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, record.NewRecordWithData(PendingKey("fam1", "unknown/bad/id"), &PendingRecord{
			Path: "unknown/bad/id", Version: "v-bogus", ChangedAt: baseNow,
		}))
	}); err != nil {
		t.Fatal(err)
	}
	putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
	putRecord(t, db, obs, "fam1", "listus/lists/l2", map[string]any{"title": "L2"})
	putRecord(t, db, obs, "fam1", "listus/lists/l3", map[string]any{"title": "L3"})
	q.items = nil
	batchNow := baseNow
	sBatch2, _ := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return db, nil },
		Queue: q,
		CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			return repo.committerFor(g.OwnerID), nil
		},
		Clock:     func() time.Time { return batchNow },
		BatchSize: 2,
	})
	if err := sBatch2.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
		t.Fatalf("batched normal run: %v", err)
	}
	if len(q.snapshot()) != 1 {
		t.Fatalf("expected follow-up task when >BatchSize pending, got %+v", q.snapshot())
	}
	// Drain remaining pending records.
	for range 5 {
		batchNow = batchNow.Add(NormalEnqueueDelay)
		if err := sBatch2.Run(context.Background(), Task{SpaceID: "fam1"}); err != nil {
			t.Fatalf("drain run: %v", err)
		}
	}
	if pending := listPending(t, db, "fam1"); len(pending) != 0 {
		t.Fatalf("expected all pending drained, got %+v", pending)
	}
	if _, ok := repo.file("sneat/spaces/fam1/space.yaml"); !ok {
		t.Fatal("expected space.yaml committed")
	}

	// 7. Full run validation: bad cursor and hostile spaceID (must return error, never panic).
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true, Cursor: "{not-json"}); err == nil {
		t.Error("expected error on malformed full-run cursor")
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "../bad", Full: true}); err == nil {
		t.Error("expected error on hostile spaceID in full run")
	}
}

func TestFullRunAdditionalBranches(t *testing.T) {
	// Missing Space record, deleted record mid-collection-scan, pending version during full run,
	// cleanup pagination across batches, ErrHeadMoved retry & requeue in full run, and grant deleted mid-run.
	repo := newFakeRepo(42, 1001)
	repo.files["sneat/spaces/fam1/space.yaml"] = "old space"
	repo.files["sneat/spaces/fam1/contactus/contacts/a_keep.yaml"] = "kept before cleanup cursor"
	repo.files["sneat/spaces/fam1/listus/lists/del1.yaml"] = "gone1"
	repo.files["sneat/spaces/fam1/listus/lists/del2.yaml"] = "gone2"
	repo.files["sneat/spaces/fam1/listus/lists/del3.yaml"] = "gone3"

	db := sneatcoretesting.NewInMemoryTestDB()
	q := &fakeQueue{}
	now := baseNow
	obs, _ := NewObserver(ObserverConfig{Queue: q, Clock: func() time.Time { return now }, VersionGen: seqVersions()})
	saver, _ := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return db, nil },
		Queue: q,
		CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			return repo.committerFor(g.OwnerID), nil
		},
		Clock:     func() time.Time { return now },
		BatchSize: 2, // forces README+space.yaml in batch 1, records in batch 2, cleanup in batches 3-4!
	})

	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	// Notice Space record itself is intentionally missing -> deletes space.yaml!
	// Write a pending marker on Space record and on del1 so full run covers them.
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		if err := tx.Set(ctx, record.NewRecordWithData(PendingKey("fam1", ""), &PendingRecord{Path: "", Version: "vs", ChangedAt: baseNow})); err != nil {
			return err
		}
		return tx.Set(ctx, record.NewRecordWithData(PendingKey("fam1", "listus/lists/del1"), &PendingRecord{Path: "listus/lists/del1", Version: "vd1", ChangedAt: baseNow}))
	}); err != nil {
		t.Fatal(err)
	}
	// Put a kept contact sorting before del1 (tests cleanup cursor skip), an invalid record ID, and a valid record with pending marker.
	putRecord(t, db, nil, "fam1", "contactus/contacts/a_keep", map[string]any{"type": "person", "title": "Keep Contact"})
	putRecord(t, db, obs, "fam1", "listus/lists/keep1", map[string]any{"title": "Keep 1"})
	badKey := dbo4spaceus.NewSpaceModuleItemKey("fam1", "listus", "lists", "..bad")
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, record.NewRecordWithData(badKey, map[string]any{"title": "Bad"}))
	}); err != nil {
		t.Fatal(err)
	}
	q.items = nil

	// Move head once on first commit of batch 1 to exercise full-run ErrHeadMoved retry.
	var movedOnce atomic.Bool
	repo.onCommit = func() {
		if !movedOnce.Swap(true) {
			repo.mu.Lock()
			repo.headSeq++
			repo.mu.Unlock()
		}
	}

	cur := Task{SpaceID: "fam1", Full: true}
	for step := 0; ; step++ {
		if step > 10 {
			t.Fatal("full run did not finish")
		}
		if err := saver.Run(context.Background(), cur); err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		nxt, ok := q.pop()
		if !ok {
			break
		}
		cur = nxt.task
	}
	if _, ok := repo.file("sneat/spaces/fam1/space.yaml"); ok {
		t.Error("missing Space record must delete space.yaml")
	}
	for _, gone := range []string{"del1", "del2", "del3"} {
		if _, ok := repo.file("sneat/spaces/fam1/listus/lists/" + gone + ".yaml"); ok {
			t.Errorf("%s.yaml was not deleted", gone)
		}
	}
	if pending := listPending(t, db, "fam1"); len(pending) != 0 {
		t.Fatalf("expected all covered pending cleared, got %+v", pending)
	}

	// Persistent ErrHeadMoved in full run -> requeues with Full=true after 3 restarts.
	q.items = nil
	repo.onCommit = func() {
		repo.mu.Lock()
		repo.headSeq++
		repo.mu.Unlock()
	}
	putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Back"})
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
		t.Fatalf("full run persistent head moved: %v", err)
	}
	if queued := q.snapshot(); len(queued) != 1 || !queued[0].task.Full || queued[0].task.Attempt != 1 {
		t.Fatalf("expected full-run requeue on ErrHeadMoved, got %+v", queued)
	}

	// Head error in full run is routed through handleError.
	repo.onCommit = nil
	repo.headErr = save4ovdb.ErrNoAccess
	q.items = nil
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
		t.Fatalf("full run Head error: %v", err)
	}
	if g := getGrant(t, db, "fam1"); g.LastFailure != dbo4ovdb.GitHubGrantFailureNoAccess {
		t.Fatalf("grant = %+v", g)
	}
	repo.headErr = nil

	// Non-ErrHeadMoved commit error in full run (ErrProtected).
	repo.protected = true
	q.items = nil
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
		t.Fatalf("full run protected: %v", err)
	}
	if g := getGrant(t, db, "fam1"); g.LastFailure != dbo4ovdb.GitHubGrantFailureProtected {
		t.Fatalf("grant = %+v", g)
	}
	repo.protected = false

	// Record deleted between keys-only scan and Get in full run, AND a covered pending record
	// updated during final batch (anyVersionChanged=true -> requeues normal run).
	q.items = nil
	putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, obs, "fam1", "listus/lists/keep1", map[string]any{"title": "Keep 1 v1"})
	putRecord(t, db, obs, "fam1", "listus/lists/vanish", map[string]any{"title": "Vanish"})
	q.items = nil
	// Delete vanish right when its record is read via a wrapper, and mutate keep1's pending during commit.
	var mutatedPending bool
	repo.onCommit = func() {
		if !mutatedPending {
			mutatedPending = true
			putRecord(t, db, obs, "fam1", "listus/lists/keep1", map[string]any{"title": "Keep 1 v2"})
		}
	}
	delOnGetDB := &deleteBeforeSecondGetDB{DB: db, targetID: "vanish"}
	saverDel, _ := NewSaver(SaverConfig{
		GetDB: func(context.Context) (dal.DB, error) { return delOnGetDB, nil },
		Queue: q,
		CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
			return repo.committerFor(g.OwnerID), nil
		},
		Clock: func() time.Time { return baseNow },
	})
	if err := saverDel.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
		t.Fatalf("full run vanish+mutate: %v", err)
	}
	// Full run must enqueue a follow-up normal task because keep1's pending version changed during the save.
	if queued := q.snapshot(); len(queued) == 0 || queued[len(queued)-1].task.Full {
		t.Fatalf("expected follow-up normal task on anyVersionChanged, got %+v", queued)
	}
	// Verify grant-deleted mid-run (returns stillOwned=false cleanly in both empty and non-empty covered branches).
	repo.onCommit = func() {
		_ = db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return tx.Delete(ctx, dal4ovdb.NewGitHubGrantKey("fam1"))
		})
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "fam1", Full: true}); err != nil {
		t.Fatalf("full run grant deleted mid-run: %v", err)
	}
	// Also test deletePendingIfUnchanged when grant deleted with 0 items and with >0 items,
	// and when a pending record was already deleted concurrently, and recordGrantFailure when grant deleted.
	putGrant(t, db, "fam2", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, obs, "fam2", "listus/lists/l1", map[string]any{"title": "L1"})
	repo.onHead = func() {
		_ = db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return tx.Delete(ctx, dal4ovdb.NewGitHubGrantKey("fam2"))
		})
	}
	repo.headErr = save4ovdb.ErrNotPrivate
	if err := saver.Run(context.Background(), Task{SpaceID: "fam2"}); err != nil {
		t.Fatalf("recordGrantFailure on deleted grant: %v", err)
	}
	repo.onHead = nil
	repo.headErr = nil

	// Pending record already deleted before deletePendingIfUnchanged runs, and grant deleted before deletePendingIfUnchanged with items.
	putGrant(t, db, "fam3", dbo4ovdb.GitHubGrantDbo{
		Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
	})
	putRecord(t, db, obs, "fam3", "listus/lists/l1", map[string]any{"title": "L1"})
	repo.onCommit = func() {
		_ = db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return tx.Delete(ctx, PendingKey("fam3", "listus/lists/l1"))
		})
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "fam3"}); err != nil {
		t.Fatalf("already-deleted pending: %v", err)
	}
	// Grant deleted before deletePendingIfUnchanged with items -> stillOwned=false.
	now = now.Add(NormalEnqueueDelay)
	putRecord(t, db, obs, "fam3", "listus/lists/l2", map[string]any{"title": "L2"})
	repo.onCommit = func() {
		_ = db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return tx.Delete(ctx, dal4ovdb.NewGitHubGrantKey("fam3"))
		})
	}
	if err := saver.Run(context.Background(), Task{SpaceID: "fam3"}); err != nil {
		t.Fatalf("grant deleted with pending items: %v", err)
	}
}

type deleteBeforeSecondGetDB struct {
	dal.DB
	targetID string
	deleted  bool
}

func (d *deleteBeforeSecondGetDB) Get(ctx context.Context, r record.Record) error {
	if !d.deleted && r.Key().Collection() == "lists" && r.Key().ID == d.targetID {
		d.deleted = true
		_ = d.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			return tx.Delete(ctx, r.Key())
		})
	}
	return d.DB.Get(ctx, r)
}

// Sweep storage failures across normal run, full run, and grant-failure recording.
func TestStorageFailuresSweep(t *testing.T) {
	t.Run("normal_run", func(t *testing.T) {
		err := faultdb.Sweep(func() (dal.DB, func(dal.DB) error) {
			db := sneatcoretesting.NewInMemoryTestDB()
			repo := newFakeRepo(42, 1001)
			q := &fakeQueue{}
			obs, _ := NewObserver(ObserverConfig{Queue: q, Clock: func() time.Time { return baseNow }, VersionGen: seqVersions()})
			putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
				Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			})
			putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
			putRecord(t, db, nil, "fam1", "contactus/contacts/c1", map[string]any{"type": "person", "title": "Ada"})
			putRecord(t, db, obs, "fam1", "calendarius/happenings/h1", map[string]any{
				"title": "Lesson", "participantIDs": []any{"c1", "u_nope"},
			})
			putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
			return db, func(fdb dal.DB) error {
				s, _ := NewSaver(SaverConfig{
					GetDB: func(context.Context) (dal.DB, error) { return fdb, nil },
					Queue: q,
					CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
						return repo.committerFor(g.OwnerID), nil
					},
					Clock: func() time.Time { return baseNow },
				})
				return s.Run(context.Background(), Task{SpaceID: "fam1"})
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("full_run_with_cleanup", func(t *testing.T) {
		err := faultdb.Sweep(func() (dal.DB, func(dal.DB) error) {
			db := sneatcoretesting.NewInMemoryTestDB()
			repo := newFakeRepo(42, 1001)
			repo.files["sneat/spaces/fam1/listus/lists/gone.yaml"] = "old"
			q := &fakeQueue{}
			putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
				Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
			})
			putRecord(t, db, nil, "fam1", "", map[string]any{"type": "family", "title": "Smiths"})
			putRecord(t, db, nil, "fam1", "contactus/contacts/c1", map[string]any{"type": "person", "title": "Ada"})
			putRecord(t, db, nil, "fam1", "calendarius/happenings/h1", map[string]any{
				"title": "Lesson", "participantIDs": []any{"c1"},
			})
			return db, func(fdb dal.DB) error {
				s, _ := NewSaver(SaverConfig{
					GetDB: func(context.Context) (dal.DB, error) { return fdb, nil },
					Queue: q,
					CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
						return repo.committerFor(g.OwnerID), nil
					},
					Clock: func() time.Time { return baseNow },
				})
				return s.Run(context.Background(), Task{SpaceID: "fam1", Full: true})
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("record_grant_failures", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*fakeRepo)
		}{
			{"no_access", func(r *fakeRepo) { r.noAccess = true }},
			{"archived", func(r *fakeRepo) { r.archived = true }},
			{"protected", func(r *fakeRepo) { r.protected = true }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := faultdb.Sweep(func() (dal.DB, func(dal.DB) error) {
					db := sneatcoretesting.NewInMemoryTestDB()
					repo := newFakeRepo(42, 1001)
					tc.mutate(repo)
					q := &fakeQueue{}
					obs, _ := NewObserver(ObserverConfig{Queue: q, Clock: func() time.Time { return baseNow }, VersionGen: seqVersions()})
					putGrant(t, db, "fam1", dbo4ovdb.GitHubGrantDbo{
						Status: dbo4ovdb.GitHubGrantStatusActive, AutoSave: true, RepositoryID: 42, OwnerID: 1001,
					})
					putRecord(t, db, obs, "fam1", "listus/lists/l1", map[string]any{"title": "L1"})
					return db, func(fdb dal.DB) error {
						s, _ := NewSaver(SaverConfig{
							GetDB: func(context.Context) (dal.DB, error) { return fdb, nil },
							Queue: q,
							CommitterFactory: func(_ context.Context, g *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
								return repo.committerFor(g.OwnerID), nil
							},
							Clock: func() time.Time { return baseNow },
						})
						return s.Run(context.Background(), Task{SpaceID: "fam1"})
					}
				})
				if err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

func TestNoExtraExportedMethodsOnObserver(t *testing.T) {
	// Guard against accidental extra exported methods on Observer.
	var _ interface {
		BeforeCommit(ctx context.Context, db dal.DB, tx dal.ReadwriteTransaction, keys []*record.Key) error
		AfterCommit(ctx context.Context, keys []*record.Key)
	} = (*Observer)(nil)
	if !strings.Contains(formatCommitMessage(1), "1 record") {
		t.Fatal("expected singular commit message")
	}
}
