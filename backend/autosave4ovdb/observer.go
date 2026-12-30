package autosave4ovdb

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/dal4ovdb"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

// ObserverConfig configures an Observer with injected seams.
type ObserverConfig struct {
	Queue           Queue
	Clock           func() time.Time
	VersionGen      func() string
	CacheTTL        time.Duration
	MaxCacheEntries int
}

type cacheEntry struct {
	connected bool
	expiresAt time.Time
}

type retryEntry struct {
	count     int
	updatedAt time.Time
}

// Observer watches Firestore commits and writes waiting records in the same
// transaction for connected Spaces. It exposes only BeforeCommit and AfterCommit.
type Observer struct {
	queue           Queue
	now             func() time.Time
	versionGen      func() string
	cacheTTL        time.Duration
	maxCacheEntries int

	mu          sync.Mutex
	cache       map[string]cacheEntry
	retrySpaces map[string]retryEntry
}

// NewObserver constructs an Observer with all dependencies injected.
func NewObserver(cfg ObserverConfig) (*Observer, error) {
	if cfg.Queue == nil {
		return nil, errors.New("queue is required")
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.VersionGen == nil {
		cfg.VersionGen = defaultVersionGenerator
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = GrantCacheTTL
	}
	if cfg.MaxCacheEntries <= 0 {
		cfg.MaxCacheEntries = DefaultMaxCacheEntries
	}
	return &Observer{
		queue:           cfg.Queue,
		now:             cfg.Clock,
		versionGen:      cfg.VersionGen,
		cacheTTL:        cfg.CacheTTL,
		maxCacheEntries: cfg.MaxCacheEntries,
		cache:           make(map[string]cacheEntry),
		retrySpaces:     make(map[string]retryEntry),
	}, nil
}

// BeforeCommit records waiting markers inside tx for every saved record of a
// connected Space and enqueues a delayed save task before the commit completes.
func (o *Observer) BeforeCommit(ctx context.Context, db dal.DB, tx dal.ReadwriteTransaction, keys []*record.Key) error {
	pathsBySpace := groupSavedPaths(keys)
	if len(pathsBySpace) == 0 {
		return nil
	}

	spaceIDs := make([]string, 0, len(pathsBySpace))
	for spaceID := range pathsBySpace {
		spaceIDs = append(spaceIDs, spaceID)
	}
	sort.Strings(spaceIDs)

	now := o.now().UTC()
	var queuedSpaces []string
	for _, spaceID := range spaceIDs {
		if !o.isSpaceConnected(ctx, db, spaceID, now) {
			continue
		}
		paths := pathsBySpace[spaceID]
		if len(paths) > MaxPendingPerTx {
			paths = []string{WildcardPath}
		} else {
			sort.Strings(paths)
		}
		for _, p := range paths {
			pending := &PendingRecord{
				Path:      p,
				Version:   o.versionGen(),
				ChangedAt: now,
			}
			if err := tx.Set(ctx, record.NewRecordWithData(PendingKey(spaceID, p), pending)); err != nil {
				return err
			}
		}
		queuedSpaces = append(queuedSpaces, spaceID)
	}

	// Queue still before commit so a server crash right after commit loses nothing.
	// A queue failure must not fail the user's write; AfterCommit retries once.
	for _, spaceID := range queuedSpaces {
		enqCtx, cancel := context.WithTimeout(ctx, observerEnqueueTimeout)
		err := o.queue.Enqueue(enqCtx, Task{SpaceID: spaceID}, NormalEnqueueDelay)
		cancel()
		if err != nil {
			o.recordEnqueueFailure(spaceID, now)
		}
	}
	return nil
}

// AfterCommit retries enqueueing once for any Space whose BeforeCommit enqueue failed.
func (o *Observer) AfterCommit(ctx context.Context, keys []*record.Key) {
	pathsBySpace := groupSavedPaths(keys)
	if len(pathsBySpace) == 0 {
		return
	}
	spaceIDs := make([]string, 0, len(pathsBySpace))
	for spaceID := range pathsBySpace {
		spaceIDs = append(spaceIDs, spaceID)
	}
	sort.Strings(spaceIDs)
	baseCtx := context.WithoutCancel(ctx)
	for _, spaceID := range spaceIDs {
		if o.consumeEnqueueFailure(spaceID) {
			enqCtx, cancel := context.WithTimeout(baseCtx, observerEnqueueTimeout)
			_ = o.queue.Enqueue(enqCtx, Task{SpaceID: spaceID}, NormalEnqueueDelay)
			cancel()
		}
	}
}

func groupSavedPaths(keys []*record.Key) map[string][]string {
	var bySpace map[string]map[string]struct{}
	for _, k := range keys {
		spaceID, recPath, ok := extractSavedRecord(k)
		if !ok {
			continue
		}
		if bySpace == nil {
			bySpace = make(map[string]map[string]struct{})
		}
		set := bySpace[spaceID]
		if set == nil {
			set = make(map[string]struct{})
			bySpace[spaceID] = set
		}
		set[recPath] = struct{}{}
	}
	if len(bySpace) == 0 {
		return nil
	}
	out := make(map[string][]string, len(bySpace))
	for spaceID, set := range bySpace {
		paths := make([]string, 0, len(set))
		for p := range set {
			paths = append(paths, p)
		}
		out[spaceID] = paths
	}
	return out
}

func (o *Observer) isSpaceConnected(ctx context.Context, db dal.DB, spaceID string, now time.Time) bool {
	o.mu.Lock()
	if entry, ok := o.cache[spaceID]; ok && now.Before(entry.expiresAt) {
		o.mu.Unlock()
		return entry.connected
	}
	o.mu.Unlock()

	// Always read through db, never tx: Firestore forbids reads after writes.
	grant := dal4ovdb.NewGitHubGrantEntry(coretypes.SpaceID(spaceID))
	err := db.Get(ctx, grant.Record)
	if err != nil {
		if record.IsNotFound(err) {
			o.putCache(spaceID, false, now)
			return false
		}
		// Treat read failures as connected so a change is never lost.
		return true
	}
	connected := isGrantConnected(grant.Data)
	o.putCache(spaceID, connected, now)
	return connected
}

func (o *Observer) putCache(spaceID string, connected bool, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, exists := o.cache[spaceID]; !exists && len(o.cache) >= o.maxCacheEntries {
		// Evict expired entries first; if still full, drop the earliest expiry.
		for k, v := range o.cache {
			if !now.Before(v.expiresAt) {
				delete(o.cache, k)
			}
		}
		if len(o.cache) >= o.maxCacheEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range o.cache {
				if oldestKey == "" || v.expiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.expiresAt
				}
			}
			delete(o.cache, oldestKey)
		}
	}
	o.cache[spaceID] = cacheEntry{
		connected: connected,
		expiresAt: now.Add(o.cacheTTL),
	}
}

func (o *Observer) recordEnqueueFailure(spaceID string, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, exists := o.retrySpaces[spaceID]; !exists && len(o.retrySpaces) >= o.maxCacheEntries {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range o.retrySpaces {
			if oldestKey == "" || v.updatedAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.updatedAt
			}
		}
		delete(o.retrySpaces, oldestKey)
	}
	entry := o.retrySpaces[spaceID]
	entry.count++
	entry.updatedAt = now
	o.retrySpaces[spaceID] = entry
}

func (o *Observer) consumeEnqueueFailure(spaceID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, ok := o.retrySpaces[spaceID]
	if !ok {
		return false
	}
	entry.count--
	if entry.count <= 0 {
		delete(o.retrySpaces, spaceID)
	} else {
		o.retrySpaces[spaceID] = entry
	}
	return true
}
