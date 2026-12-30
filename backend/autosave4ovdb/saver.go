package autosave4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/save4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

// SaverConfig configures a Saver with injected dependencies.
type SaverConfig struct {
	GetDB            DBGetter
	Queue            Queue
	CommitterFactory CommitterFactory
	Clock            func() time.Time
	BatchSize        int
}

// Saver drains waiting records and executes full-Space syncs to GitHub.
type Saver struct {
	getDB            DBGetter
	queue            Queue
	committerFactory CommitterFactory
	now              func() time.Time
	batchSize        int
}

// NewSaver constructs a Saver with all dependencies injected.
func NewSaver(cfg SaverConfig) (*Saver, error) {
	if cfg.GetDB == nil {
		return nil, errors.New("database getter is required")
	}
	if cfg.Queue == nil {
		return nil, errors.New("queue is required")
	}
	if cfg.CommitterFactory == nil {
		return nil, errors.New("committer factory is required")
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 || batchSize > MaxBatchFiles {
		batchSize = MaxBatchFiles
	}
	if batchSize < 2 {
		batchSize = 2
	}
	return &Saver{
		getDB:            cfg.GetDB,
		queue:            cfg.Queue,
		committerFactory: cfg.CommitterFactory,
		now:              cfg.Clock,
		batchSize:        batchSize,
	}, nil
}

// StartSaving queues a full save now and another after two minutes to cover
// changes written while other servers still held a 60-second negative cache.
func (s *Saver) StartSaving(ctx context.Context, spaceID string) error {
	if err := coretypes.ValidateSpaceID(coretypes.SpaceID(spaceID)); err != nil {
		return err
	}
	if err := s.queue.Enqueue(ctx, Task{SpaceID: spaceID, Full: true}, 0); err != nil {
		return fmt.Errorf("enqueue immediate full save: %w", err)
	}
	if err := s.queue.Enqueue(ctx, Task{SpaceID: spaceID, Full: true}, SecondFullRunDelay); err != nil {
		return fmt.Errorf("enqueue delayed full save: %w", err)
	}
	return nil
}

// Run executes one normal or full save task for task.SpaceID.
func (s *Saver) Run(ctx context.Context, task Task) error {
	if err := coretypes.ValidateSpaceID(coretypes.SpaceID(task.SpaceID)); err != nil {
		return err
	}
	db, err := s.getDB(ctx)
	if err != nil {
		return err
	}
	grantEntry := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(task.SpaceID))
	if err := db.Get(ctx, grantEntry.Record); err != nil {
		if record.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !isGrantConnected(grantEntry.Data) {
		return nil
	}
	// Every change queues its own run and one run saves them all, so most runs
	// find nothing left and must end before they call GitHub.
	if !task.Full {
		waiting, err := readPendingRecords(ctx, db, task.SpaceID, 1)
		if err != nil {
			return err
		}
		if len(waiting) == 0 {
			return nil
		}
		// At most one commit every 10 seconds for a Space: a normal run whose grant
		// saved less than 10 seconds ago requeues for the remaining time without
		// touching GitHub.
		since := s.now().UTC().Sub(grantEntry.Data.LastSavedAt.UTC())
		if since < minCommitInterval {
			return s.requeue(ctx, task, minCommitInterval-max(since, 0))
		}
	}
	committer, err := s.committerFactory(ctx, grantEntry.Data)
	if err != nil {
		return s.handleError(ctx, db, grantEntry.Data, task, err)
	}
	if task.Full {
		return s.runFull(ctx, db, grantEntry.Data, committer, task, task)
	}
	return s.runNormal(ctx, db, grantEntry.Data, committer, task)
}

type pendingItem struct {
	key *record.Key
	rec PendingRecord
}

func (s *Saver) runNormal(ctx context.Context, db dal.DB, grant *dbo4ovdb.GitHubGrantDbo, committer Committer, task Task) error {
	spaceID := task.SpaceID
	for retries := 0; ; retries++ {
		// Read Head FIRST, then waiting records, then the records themselves.
		head, err := committer.Head(ctx)
		if err != nil {
			return s.handleError(ctx, db, grant, task, err)
		}

		items, err := readPendingRecords(ctx, db, spaceID, s.batchSize+1)
		if err != nil {
			return err
		}
		// A wildcard waiting record escalates directly to a full save. Look for it after
		// reading the list, so that one in the list is never taken for a record and
		// removed without saving everything. The marker stays until that save has
		// finished, so a failed attempt is retried as this normal run: it ends at once
		// if another run has saved everything meanwhile.
		if _, found, err := readPendingVersion(ctx, db, spaceID, WildcardPath); err != nil {
			return err
		} else if found {
			return s.runFull(ctx, db, grant, committer, Task{SpaceID: spaceID, Full: true}, task)
		}
		if len(items) == 0 {
			return nil
		}
		hasMore := len(items) > s.batchSize
		if hasMore {
			items = items[:s.batchSize]
		}

		spaceData, spaceExists, err := readRawRecord(ctx, db, dbo4spaceus.NewSpaceKey(coretypes.SpaceID(spaceID)))
		if err != nil {
			return err
		}
		spaceType, _ := spaceData["type"].(string)

		var upserts []save4ovdb.File
		var deletePaths []string
		for _, it := range items {
			repoPath, ok := save4ovdb.FilePath(spaceID, it.rec.Path)
			if !ok {
				continue
			}
			var data map[string]any
			var exists bool
			if it.rec.Path == "" {
				data, exists = spaceData, spaceExists
			} else {
				recKey, _ := recordKeyForPath(spaceID, it.rec.Path)
				data, exists, err = readRawRecord(ctx, db, recKey)
				if err != nil {
					return err
				}
			}
			if !exists {
				deletePaths = append(deletePaths, repoPath)
				continue
			}
			// Path was validated by FilePath; YAML encoding into a buffer cannot fail.
			file, keep, _ := save4ovdb.RecordFile(spaceID, spaceType, it.rec.Path, data)
			if !keep {
				deletePaths = append(deletePaths, repoPath)
				continue
			}
			upserts = append(upserts, file)
		}

		if err := resolveParticipants(ctx, db, spaceID, upserts); err != nil {
			return err
		}

		var commitSHA string
		var changed bool
		if len(upserts) > 0 || len(deletePaths) > 0 {
			msg := formatCommitMessage(len(upserts) + len(deletePaths))
			commitSHA, changed, err = committer.Commit(ctx, head, msg, upserts, deletePaths)
			if errors.Is(err, save4ovdb.ErrHeadMoved) {
				if retries < maxHeadMovedRetries {
					continue
				}
				return s.requeue(ctx, Task{SpaceID: spaceID, Attempt: task.Attempt + 1}, NormalEnqueueDelay)
			}
			if err != nil {
				return s.handleError(ctx, db, grant, task, err)
			}
		}

		stillOwned, anyVersionChanged, err := s.deletePendingIfUnchanged(ctx, db, spaceID, grant, items)
		if err != nil {
			return err
		}
		if err := s.updateGrantSuccess(ctx, db, spaceID, grant, commitSHA, changed, changed); err != nil {
			return err
		}
		if stillOwned && (hasMore || anyVersionChanged) {
			return s.requeue(ctx, Task{SpaceID: spaceID}, NormalEnqueueDelay)
		}
		return nil
	}
}

type fullCursor struct {
	Phase       int    `json:"p,omitempty"`
	AfterID     string `json:"a,omitempty"`
	Started     bool   `json:"s,omitempty"`
	StarVersion string `json:"sv,omitempty"`
}

const phaseCleanup = 5

// runFull saves one batch of the whole Space. retry is the task to queue again
// when this batch fails.
func (s *Saver) runFull(ctx context.Context, db dal.DB, grant *dbo4ovdb.GitHubGrantDbo, committer Committer, task, retry Task) error {
	spaceID := task.SpaceID
	var cur fullCursor
	if task.Cursor != "" {
		if err := json.Unmarshal([]byte(task.Cursor), &cur); err != nil {
			return fmt.Errorf("decode full-save cursor: %w", err)
		}
	}
	// task.SpaceID was validated by coretypes.ValidateSpaceID in Run.
	spaceFolder, _ := save4ovdb.SpaceFolder(spaceID)

	for retries := 0; ; retries++ {
		// Read Head FIRST on every batch so we never commit on a stale tree.
		head, err := committer.Head(ctx)
		if err != nil {
			return s.handleError(ctx, db, grant, retry, err)
		}

		nextCur := cur
		budget := s.batchSize
		moreWork := false
		var upserts []save4ovdb.File
		var deletePaths []string
		var covered []pendingItem

		// Read waiting records ONCE per batch BEFORE reading any records (at most 401).
		// Any waiting records beyond MaxBatchFiles stay for a normal run queued at the end.
		pendingItems, err := readPendingRecords(ctx, db, spaceID, maxFullPendingReads)
		if err != nil {
			return err
		}
		if len(pendingItems) > MaxBatchFiles {
			pendingItems = pendingItems[:MaxBatchFiles]
		}
		pendingByPath := make(map[string]pendingItem, len(pendingItems))
		for _, it := range pendingItems {
			pendingByPath[it.rec.Path] = it
		}

		if !nextCur.Started {
			// Read the marker by its key: the list above is limited, and a marker that is
			// missed here is never removed and starts one full save after another.
			version, _, err := readPendingVersion(ctx, db, spaceID, WildcardPath)
			if err != nil {
				return err
			}
			nextCur.StarVersion = version
			if it, found := pendingByPath[""]; found {
				covered = append(covered, it)
			}
			upserts = append(upserts, save4ovdb.File{
				Path:    save4ovdb.READMEPath,
				Content: []byte(save4ovdb.README()),
			})
			budget--
		}

		spaceData, spaceExists, err := readRawRecord(ctx, db, dbo4spaceus.NewSpaceKey(coretypes.SpaceID(spaceID)))
		if err != nil {
			return err
		}
		spaceType, _ := spaceData["type"].(string)

		if !nextCur.Started {
			spacePath, _ := save4ovdb.FilePath(spaceID, "")
			if !spaceExists {
				deletePaths = append(deletePaths, spacePath)
			} else {
				// spaceID was validated by SpaceFolder; YAML encoding into a buffer cannot fail.
				file, _, _ := save4ovdb.RecordFile(spaceID, spaceType, "", spaceData)
				upserts = append(upserts, file)
			}
			budget--
			nextCur.Started = true
		}

		for nextCur.Phase < len(savedCollections) && budget > 0 {
			coll := savedCollections[nextCur.Phase]
			records, err := readCollectionRecords(ctx, db, spaceID, coll, nextCur.AfterID, budget+1)
			if err != nil {
				return err
			}
			hasMoreInColl := len(records) > budget
			if hasMoreInColl {
				records = records[:budget]
			}
			for _, rec := range records {
				recPath := string(coll.ext) + "/" + coll.coll + "/" + rec.id
				repoPath, ok := save4ovdb.FilePath(spaceID, recPath)
				nextCur.AfterID = rec.id
				if !ok {
					continue
				}
				if it, found := pendingByPath[recPath]; found {
					covered = append(covered, it)
				}
				// Path was validated by FilePath; YAML encoding into a buffer cannot fail.
				file, keep, _ := save4ovdb.RecordFile(spaceID, spaceType, recPath, rec.data)
				if !keep {
					deletePaths = append(deletePaths, repoPath)
				} else {
					upserts = append(upserts, file)
				}
				budget--
			}
			if hasMoreInColl {
				moreWork = true
				break
			}
			nextCur.Phase++
			nextCur.AfterID = ""
		}
		if nextCur.Phase < len(savedCollections) {
			moreWork = true
		}

		// After the last collection batch, delete stale files inside this Space's
		// folder only, checking Firestore immediately before committing.
		if !moreWork && nextCur.Phase == phaseCleanup {
			upsertedPaths := make(map[string]bool, len(upserts))
			for _, f := range upserts {
				upsertedPaths[f.Path] = true
			}
			prefix := spaceFolder + "/"
			var repoPaths []string
			for p := range head.Paths {
				if strings.HasPrefix(p, prefix) {
					repoPaths = append(repoPaths, p)
				}
			}
			sort.Strings(repoPaths)

			for _, repoPath := range repoPaths {
				if nextCur.AfterID != "" && repoPath <= nextCur.AfterID {
					continue
				}
				if upsertedPaths[repoPath] {
					continue
				}
				if budget == 0 {
					moreWork = true
					break
				}
				recPath, ok := repoPathToRecordPath(spaceID, repoPath)
				if !ok {
					deletePaths = append(deletePaths, repoPath)
					budget--
					nextCur.AfterID = repoPath
					continue
				}
				recKey, _ := recordKeyForPath(spaceID, recPath)
				data, exists, err := readRawRecord(ctx, db, recKey)
				if err != nil {
					return err
				}
				// Kept files cost a read too, so a big Space is cleaned up over several runs.
				budget--
				shouldDelete := !exists
				if exists {
					// Path was validated by repoPathToRecordPath; YAML encoding cannot fail.
					_, keep, _ := save4ovdb.RecordFile(spaceID, spaceType, recPath, data)
					shouldDelete = !keep
				}
				if shouldDelete {
					deletePaths = append(deletePaths, repoPath)
					if it, foundPending := pendingByPath[recPath]; foundPending {
						covered = append(covered, it)
					}
				}
				nextCur.AfterID = repoPath
			}
		}

		if err := resolveParticipants(ctx, db, spaceID, upserts); err != nil {
			return err
		}

		var commitSHA string
		var changed bool
		if len(upserts) > 0 || len(deletePaths) > 0 {
			msg := formatCommitMessage(len(upserts) + len(deletePaths))
			commitSHA, changed, err = committer.Commit(ctx, head, msg, upserts, deletePaths)
			if errors.Is(err, save4ovdb.ErrHeadMoved) {
				if retries < maxHeadMovedRetries {
					continue
				}
				retry.Attempt++
				return s.requeue(ctx, retry, NormalEnqueueDelay)
			}
			if err != nil {
				return s.handleError(ctx, db, grant, retry, err)
			}
		}

		// Clear "*" only once the full run has finished every batch and cleanup.
		if !moreWork && nextCur.StarVersion != "" {
			covered = append(covered, pendingItem{
				key: PendingKey(spaceID, WildcardPath),
				rec: PendingRecord{Path: WildcardPath, Version: nextCur.StarVersion},
			})
		}

		stillOwned, _, err := s.deletePendingIfUnchanged(ctx, db, spaceID, grant, covered)
		if err != nil {
			return err
		}
		if err := s.updateGrantSuccess(ctx, db, spaceID, grant, commitSHA, changed, changed || !moreWork); err != nil {
			return err
		}
		if !stillOwned {
			return nil
		}
		if moreWork {
			encoded, _ := json.Marshal(nextCur)
			return s.requeue(ctx, Task{SpaceID: spaceID, Full: true, Cursor: string(encoded)}, NormalEnqueueDelay)
		}
		// Records can still wait: changed during this save, more than one batch reads, or
		// deleted before it, so that neither a record nor a file led to them.
		left, err := readPendingRecords(ctx, db, spaceID, 1)
		if err != nil {
			return err
		}
		if len(left) > 0 {
			return s.requeue(ctx, Task{SpaceID: spaceID}, NormalEnqueueDelay)
		}
		return nil
	}
}

func (s *Saver) deletePendingIfUnchanged(
	ctx context.Context,
	db dal.DB,
	spaceID string,
	expectedGrant *dbo4ovdb.GitHubGrantDbo,
	items []pendingItem,
) (stillOwned bool, anyVersionChanged bool, err error) {
	if len(items) == 0 {
		// Verify grant ownership even with no waiting records so a stale full-run
		// batch does not enqueue a follow-up batch for a reconnected Space.
		grantEntry := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(spaceID))
		if err := db.Get(ctx, grantEntry.Record); err != nil {
			if record.IsNotFound(err) {
				return false, false, nil
			}
			return false, false, err
		}
		return sameActiveBinding(grantEntry.Data, expectedGrant), false, nil
	}
	stillOwned = true
	for start := 0; start < len(items); start += pendingDeleteChunkSize {
		chunk := items[start:min(start+pendingDeleteChunkSize, len(items))]
		var chunkOwned, chunkChanged bool
		err := db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
			chunkOwned = true
			chunkChanged = false
			grantEntry := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(spaceID))
			if err := tx.Get(ctx, grantEntry.Record); err != nil {
				if record.IsNotFound(err) {
					chunkOwned = false
					return nil
				}
				return err
			}
			if !sameActiveBinding(grantEntry.Data, expectedGrant) {
				chunkOwned = false
				return nil
			}
			// Read every pending record before deleting any (Firestore transaction rule).
			var toDelete []*record.Key
			for _, it := range chunk {
				var current PendingRecord
				rec := record.NewRecordWithData(it.key, &current)
				if err := tx.Get(ctx, rec); err != nil {
					if record.IsNotFound(err) {
						continue
					}
					return err
				}
				if current.Version == it.rec.Version {
					toDelete = append(toDelete, it.key)
				} else {
					chunkChanged = true
				}
			}
			for _, key := range toDelete {
				if err := tx.Delete(ctx, key); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return false, false, err
		}
		if !chunkOwned {
			return false, false, nil
		}
		if chunkChanged {
			anyVersionChanged = true
		}
	}
	return stillOwned, anyVersionChanged, nil
}

func (s *Saver) updateGrantSuccess(ctx context.Context, db dal.DB, spaceID string, expected *dbo4ovdb.GitHubGrantDbo, commitSHA string, changed, updateLastSavedAt bool) error {
	if !updateLastSavedAt && expected.Status == dbo4ovdb.GitHubGrantStatusActive && expected.LastFailure == "" {
		return nil
	}
	now := s.now().UTC()
	return db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		grantEntry := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(spaceID))
		if err := tx.Get(ctx, grantEntry.Record); err != nil {
			if record.IsNotFound(err) {
				return nil
			}
			return err
		}
		if !sameActiveBinding(grantEntry.Data, expected) {
			return nil
		}
		grantEntry.Data.Status = dbo4ovdb.GitHubGrantStatusActive
		grantEntry.Data.LastFailure = ""
		grantEntry.Data.UpdatedAt = now
		if updateLastSavedAt {
			grantEntry.Data.LastSavedAt = now
		}
		if changed && commitSHA != "" {
			grantEntry.Data.LastCommit = commitSHA
		}
		return tx.Set(ctx, grantEntry.Record)
	})
}

func (s *Saver) recordGrantFailure(ctx context.Context, db dal.DB, spaceID string, expected *dbo4ovdb.GitHubGrantDbo, reason string, stopAutoSave bool) error {
	now := s.now().UTC()
	return db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		grantEntry := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(spaceID))
		if err := tx.Get(ctx, grantEntry.Record); err != nil {
			if record.IsNotFound(err) {
				return nil
			}
			return err
		}
		if !sameActiveBinding(grantEntry.Data, expected) {
			return nil
		}
		grantEntry.Data.Status = dbo4ovdb.GitHubGrantStatusBroken
		grantEntry.Data.LastFailure = reason
		grantEntry.Data.UpdatedAt = now
		if stopAutoSave {
			grantEntry.Data.AutoSave = false
		}
		return tx.Set(ctx, grantEntry.Record)
	})
}

func sameActiveBinding(current, expected *dbo4ovdb.GitHubGrantDbo) bool {
	return isGrantConnected(current) &&
		current.RepositoryID == expected.RepositoryID &&
		current.OwnerID == expected.OwnerID
}

func (s *Saver) handleError(ctx context.Context, db dal.DB, grant *dbo4ovdb.GitHubGrantDbo, task Task, err error) error {
	var rl *save4ovdb.RateLimitError
	if errors.As(err, &rl) {
		return s.requeue(ctx, task, max(rl.WaitAfter, minRateLimitWait))
	}
	var tokErr *token4ovdb.InstallationTokenError
	if errors.As(err, &tokErr) {
		if tokErr.RateLimited {
			return s.requeue(ctx, task, max(tokErr.WaitAfter, minRateLimitWait))
		}
		if tokErr.IsGrantRevoked() {
			err = save4ovdb.ErrNoAccess
		}
	}

	failure := ""
	switch {
	case errors.Is(err, save4ovdb.ErrNotPrivate):
		return s.recordGrantFailure(ctx, db, task.SpaceID, grant, dbo4ovdb.GitHubGrantFailureNotPrivate, true)
	case errors.Is(err, save4ovdb.ErrOwnerChanged):
		return s.recordGrantFailure(ctx, db, task.SpaceID, grant, dbo4ovdb.GitHubGrantFailureOwnerChanged, true)
	case errors.Is(err, save4ovdb.ErrNoAccess):
		failure = dbo4ovdb.GitHubGrantFailureNoAccess
	case errors.Is(err, save4ovdb.ErrArchived):
		failure = dbo4ovdb.GitHubGrantFailureArchived
	case errors.Is(err, save4ovdb.ErrProtected):
		failure = dbo4ovdb.GitHubGrantFailureProtected
	}

	// Do not multiply retry chains when the grant was already broken at start:
	// the chain that started when it broke is still running and saves all waiting records.
	hasChain := failure != "" && grant.Status == dbo4ovdb.GitHubGrantStatusBroken && !task.Full && task.Attempt == 0
	if !hasChain {
		// Queue first: if the grant were marked broken and queueing then failed, the
		// repeated task would believe that a chain exists and end it.
		next := task
		next.Attempt++
		if err := s.requeue(ctx, next, retryDelay(task.Attempt)); err != nil {
			return err
		}
	}
	if failure == "" {
		return nil
	}
	return s.recordGrantFailure(ctx, db, task.SpaceID, grant, failure, false)
}

func (s *Saver) requeue(ctx context.Context, task Task, delay time.Duration) error {
	return s.queue.Enqueue(ctx, task, delay)
}

func retryDelay(attempt int) time.Duration {
	if attempt <= 0 {
		return minRetryDelay
	}
	d := minRetryDelay
	for range attempt {
		if d >= maxRetryDelay/2 {
			return maxRetryDelay
		}
		d *= 2
	}
	return d
}

func formatCommitMessage(recordCount int) string {
	if recordCount == 1 {
		return "Save 1 record"
	}
	return fmt.Sprintf("Save %d records", recordCount)
}

func readPendingVersion(ctx context.Context, db dal.DB, spaceID, recordPath string) (string, bool, error) {
	var p PendingRecord
	rec := record.NewRecordWithData(PendingKey(spaceID, recordPath), &p)
	if err := db.Get(ctx, rec); err != nil {
		if record.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return p.Version, true, nil
}

func readPendingRecords(ctx context.Context, db dal.DB, spaceID string, limit int) ([]pendingItem, error) {
	ovdbKey := dbo4spaceus.NewSpaceModuleKey(coretypes.SpaceID(spaceID), const4ovdb.ExtensionID)
	collRef := dal.NewCollectionRef(PendingCollection, "", ovdbKey)
	q := dal.From(collRef).NewQuery().
		OrderBy(dal.Ascending(dal.DocumentID())).
		Limit(limit).
		SelectIntoRecord(func() record.Record {
			return record.NewRecordWithIncompleteKey(PendingCollection, reflect.String, new(PendingRecord))
		})
	recs, err := dal.ExecuteQueryAndReadAllToRecords(ctx, q, db)
	if err != nil {
		return nil, err
	}
	out := make([]pendingItem, 0, len(recs))
	for _, r := range recs {
		out = append(out, pendingItem{
			key: r.Key(),
			rec: *r.Data().(*PendingRecord),
		})
	}
	return out, nil
}

type collectionRecord struct {
	id   string
	data map[string]any
}

func readCollectionRecords(ctx context.Context, db dal.DB, spaceID string, coll savedCollection, afterID string, limit int) ([]collectionRecord, error) {
	modKey := dbo4spaceus.NewSpaceModuleKey(coretypes.SpaceID(spaceID), coll.ext)
	collRef := dal.NewCollectionRef(coll.coll, "", modKey)
	b := dal.From(collRef).NewQuery().
		OrderBy(dal.Ascending(dal.DocumentID())).
		Limit(limit)
	if afterID != "" {
		b = b.StartAfter(dal.Cursor(afterID))
	}
	q := b.SelectIntoRecord(func() record.Record {
		return record.NewRecordWithIncompleteKey(coll.coll, reflect.String, new(map[string]any))
	})
	recs, err := dal.ExecuteQueryAndReadAllToRecords(ctx, q, db)
	if err != nil {
		return nil, err
	}
	out := make([]collectionRecord, 0, len(recs))
	for _, r := range recs {
		if id, ok := r.Key().ID.(string); ok {
			out = append(out, collectionRecord{
				id:   id,
				data: *r.Data().(*map[string]any),
			})
		}
	}
	return out, nil
}

func readRawRecord(ctx context.Context, db dal.DB, key *record.Key) (map[string]any, bool, error) {
	var data map[string]any
	rec := record.NewRecordWithData(key, &data)
	if err := db.Get(ctx, rec); err != nil {
		if record.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}

func resolveParticipants(ctx context.Context, db dal.DB, spaceID string, files []save4ovdb.File) error {
	toCheck := make(map[string]bool)
	for _, f := range files {
		for _, id := range f.ContactIDsToCheck {
			toCheck[id] = false
		}
	}
	if len(toCheck) == 0 {
		return nil
	}
	for id := range toCheck {
		key := dbo4spaceus.NewSpaceModuleItemKey(coretypes.SpaceID(spaceID), "contactus", "contacts", id)
		_, exists, err := readRawRecord(ctx, db, key)
		if err != nil {
			return err
		}
		toCheck[id] = exists
	}
	for i := range files {
		if len(files[i].ContactIDsToCheck) == 0 {
			continue
		}
		// YAML encoding of happeningDoc into a buffer cannot fail.
		files[i], _ = save4ovdb.KeepContactParticipants(files[i], toCheck)
	}
	return nil
}
