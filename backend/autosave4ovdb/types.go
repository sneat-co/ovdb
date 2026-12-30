// Package autosave4ovdb records which Space records need saving to a connected
// private GitHub repository and commits them safely in the background.
package autosave4ovdb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/const4ovdb"
	"github.com/sneat-co/ovdb/backend/dbo4ovdb"
	"github.com/sneat-co/ovdb/backend/save4ovdb"
	"github.com/sneat-co/ovdb/backend/token4ovdb"
	"github.com/sneat-co/sneat-core-modules/spaceus/dbo4spaceus"
	"github.com/sneat-co/sneat-go-core/coretypes"
)

const (
	// PendingCollection holds per-record save markers at
	// spaces/{spaceID}/ext/ovdb/githubPending/{hash(path)}.
	PendingCollection = "githubPending"

	// WildcardPath marks that a full save of the Space is required (written when
	// more than MaxPendingPerTx saved records change in one transaction).
	WildcardPath = "*"

	// MaxPendingPerTx is the maximum number of individual waiting records written
	// for one Space in a single transaction before collapsing to WildcardPath.
	MaxPendingPerTx = 200

	// MaxBatchFiles is the maximum number of files read and committed in one run.
	MaxBatchFiles = 400

	// NormalEnqueueDelay batches bursts of writes into a single commit and stays
	// under GitHub's content-creation rate limit.
	NormalEnqueueDelay = 10 * time.Second

	// SecondFullRunDelay schedules a second full pass after connecting so writes
	// observed by servers with a stale 60s negative cache are not missed.
	SecondFullRunDelay = 2 * time.Minute

	// GrantCacheTTL bounds how long the observer caches whether a Space is connected.
	GrantCacheTTL = 60 * time.Second

	// DefaultMaxCacheEntries bounds the observer's in-memory connection cache.
	DefaultMaxCacheEntries = 4096

	maxHeadMovedRetries    = 3
	minCommitInterval      = 10 * time.Second
	minRateLimitWait       = 10 * time.Second
	observerEnqueueTimeout = 3 * time.Second
	maxFullPendingReads    = MaxBatchFiles + 1
	minRetryDelay          = 30 * time.Second
	maxRetryDelay          = time.Hour
	pendingDeleteChunkSize = 100
)

// Task is the plain JSON payload enqueued for background Space saves and
// expired connection-session cleanup.
type Task struct {
	SpaceID string `json:"spaceID,omitempty"`
	Full    bool   `json:"full,omitempty"`
	Cursor  string `json:"cursor,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
	Session string `json:"session,omitempty"`
}

// Queue enqueues background save tasks with an optional delay.
type Queue interface {
	Enqueue(ctx context.Context, task Task, delay time.Duration) error
}

// DBGetter returns the database for a request context.
type DBGetter func(ctx context.Context) (dal.DB, error)

// Committer reads the head of a connected repository and applies commits onto it.
type Committer interface {
	Head(ctx context.Context) (save4ovdb.RepoHead, error)
	Commit(ctx context.Context, head save4ovdb.RepoHead, message string, upserts []save4ovdb.File, deletePaths []string) (commitSHA string, changed bool, err error)
}

// CommitterFactory builds a Committer for a Space's GitHub grant.
type CommitterFactory func(ctx context.Context, grant *dbo4ovdb.GitHubGrantDbo) (Committer, error)

// PendingRecord is stored at spaces/{spaceID}/ext/ovdb/githubPending/{hash}.
// It holds no record content — only the path and a fresh version per write.
type PendingRecord struct {
	Path      string    `json:"path" firestore:"path"`
	Version   string    `json:"version" firestore:"version"`
	ChangedAt time.Time `json:"changedAt" firestore:"changedAt"`
}

// NewGitHubCommitterFactory builds a CommitterFactory backed by token4ovdb and
// save4ovdb. Each token is scoped to one repository by numeric ID with only
// contents:write and metadata:read.
func NewGitHubCommitterFactory(minter *token4ovdb.Minter, httpClient *http.Client, opts ...save4ovdb.CommitterOption) CommitterFactory {
	return func(_ context.Context, grant *dbo4ovdb.GitHubGrantDbo) (Committer, error) {
		if minter == nil {
			return nil, errors.New("token minter is required")
		}
		if grant == nil {
			return nil, errors.New("github grant is required")
		}
		tokens := minter.RepositoryIDProvider(grant.InstallationID, grant.RepositoryID, token4ovdb.AutoSavePermissions)
		return save4ovdb.NewCommitter(grant.RepositoryID, grant.OwnerID, tokens, httpClient, opts...)
	}
}

// PendingKey returns the key for a Space's waiting record for recordPath.
func PendingKey(spaceID, recordPath string) *record.Key {
	return dbo4spaceus.NewSpaceModuleItemKey(coretypes.SpaceID(spaceID), const4ovdb.ExtensionID, PendingCollection, pendingDocID(recordPath))
}

func pendingDocID(recordPath string) string {
	sum := sha256.Sum256([]byte(recordPath))
	return hex.EncodeToString(sum[:16])
}

func defaultVersionGenerator() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

// isGrantConnected reports whether automatic saving is enabled for grant.
// Old grants without repositoryID or ownerID are never saved automatically.
func isGrantConnected(grant *dbo4ovdb.GitHubGrantDbo) bool {
	return grant != nil &&
		grant.AutoSave &&
		grant.Status != dbo4ovdb.GitHubGrantStatusRevoked &&
		grant.RepositoryID > 0 &&
		grant.OwnerID > 0 &&
		grant.InstallationID > 0
}

type savedCollection struct {
	ext  coretypes.ExtID
	coll string
}

var savedCollections = []savedCollection{
	{ext: "contactus", coll: "contacts"},
	{ext: "calendarius", coll: "happenings"},
	{ext: "calendarius", coll: "days"},
	{ext: "assetus", coll: "assets"},
	{ext: "listus", coll: "lists"},
}

// extractSavedRecord extracts (spaceID, recordPath) if k points to a Space
// record or an allowlisted extension record under spaces/{spaceID}.
func extractSavedRecord(k *record.Key) (string, string, bool) {
	if k == nil {
		return "", "", false
	}
	var chain []*record.Key
	for cur := k; cur != nil; cur = cur.Parent() {
		chain = append(chain, cur)
	}
	// Reverse so chain[0] is the root collection.
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	if chain[0].Collection() != "spaces" {
		return "", "", false
	}
	spaceID := keyStringID(chain[0].ID)
	if coretypes.ValidateSpaceID(coretypes.SpaceID(spaceID)) != nil {
		return "", "", false
	}
	var recordPath string
	switch len(chain) {
	case 1:
		recordPath = ""
	case 3:
		if chain[1].Collection() != "ext" {
			return "", "", false
		}
		extID := keyStringID(chain[1].ID)
		coll := chain[2].Collection()
		itemID := keyStringID(chain[2].ID)
		if extID == "" || coll == "" || itemID == "" {
			return "", "", false
		}
		recordPath = extID + "/" + coll + "/" + itemID
	default:
		return "", "", false
	}
	if _, ok := save4ovdb.FilePath(spaceID, recordPath); !ok {
		return "", "", false
	}
	return spaceID, recordPath, true
}

func keyStringID(id any) string {
	if id == nil {
		return ""
	}
	if s, ok := id.(string); ok {
		return s
	}
	if rv := reflect.ValueOf(id); rv.Kind() == reflect.String {
		return rv.String()
	}
	return ""
}

func recordKeyForPath(spaceID, recordPath string) (*record.Key, bool) {
	if recordPath == "" {
		return dbo4spaceus.NewSpaceKey(coretypes.SpaceID(spaceID)), true
	}
	rel := strings.TrimPrefix(recordPath, "ext/")
	parts := strings.Split(rel, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, false
	}
	return dbo4spaceus.NewSpaceModuleItemKey(coretypes.SpaceID(spaceID), coretypes.ExtID(parts[0]), parts[1], parts[2]), true
}

// repoPathToRecordPath maps a repository path below sneat/spaces/{spaceID}/
// back to its Firestore recordPath if it belongs to an allowlisted kind.
func repoPathToRecordPath(spaceID, repoPath string) (string, bool) {
	folder, err := save4ovdb.SpaceFolder(spaceID)
	if err != nil {
		return "", false
	}
	prefix := folder + "/"
	if !strings.HasPrefix(repoPath, prefix) {
		return "", false
	}
	rel := strings.TrimPrefix(repoPath, prefix)
	if rel == "space.yaml" {
		return "", true
	}
	if !strings.HasSuffix(rel, ".yaml") {
		return "", false
	}
	parts := strings.Split(strings.TrimSuffix(rel, ".yaml"), "/")
	if len(parts) != 3 {
		return "", false
	}
	id, ok := decodeSegment(parts[2])
	if !ok {
		return "", false
	}
	recPath := parts[0] + "/" + parts[1] + "/" + id
	canonical, ok := save4ovdb.FilePath(spaceID, recPath)
	if !ok || canonical != repoPath {
		return "", false
	}
	return recPath, true
}

func decodeSegment(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) {
				return "", false
			}
			hi, ok1 := fromLowerHex(s[i+1])
			lo, ok2 := fromLowerHex(s[i+2])
			if !ok1 || !ok2 {
				return "", false
			}
			b.WriteByte(hi<<4 | lo)
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	out := b.String()
	if !utf8.ValidString(out) {
		return "", false
	}
	return out, true
}

func fromLowerHex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}
