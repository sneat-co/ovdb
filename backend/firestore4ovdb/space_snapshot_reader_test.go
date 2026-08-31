// Copyright 2026 Sneat

package firestore4ovdb

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/genproto/googleapis/type/latlng"

	"github.com/sneat-co/ovdb/backend/export4ovdb"
)

type fakeSnapshotSource struct {
	inventories   []documentInventory
	readTime      time.Time
	reads         map[string]documentRead
	discoverErr   error
	discoverErrAt int
	rootErr       error
	readErr       error
	discoverCall  int
}

type fakeFirestoreAccess struct {
	root          documentHandle
	collections   map[string][]collectionHandle
	documents     map[string][]documentHandle
	reads         map[string]documentRead
	readTimes     map[string]time.Time
	collectionErr error
	documentErr   error
	getErr        error
	gotReadTime   *time.Time
}

func (a *fakeFirestoreAccess) Root(string) documentHandle { return a.root }

func (a *fakeFirestoreAccess) Collections(_ context.Context, document documentHandle) ([]collectionHandle, error) {
	if a.collectionErr != nil {
		return nil, a.collectionErr
	}
	return a.collections[document.id], nil
}

func (a *fakeFirestoreAccess) Documents(_ context.Context, collection collectionHandle) ([]documentHandle, error) {
	if a.documentErr != nil {
		return nil, a.documentErr
	}
	return a.documents[collection.id], nil
}

func (a *fakeFirestoreAccess) Get(_ context.Context, document documentHandle, readTime *time.Time) (documentRead, time.Time, error) {
	a.gotReadTime = readTime
	if a.getErr != nil {
		return documentRead{}, time.Time{}, a.getErr
	}
	return a.reads[document.id], a.readTimes[document.id], nil
}

func (s *fakeSnapshotSource) Discover(context.Context, string) (documentInventory, error) {
	if s.discoverErr != nil && (s.discoverErrAt == 0 || s.discoverCall+1 == s.discoverErrAt) {
		return documentInventory{}, s.discoverErr
	}
	index := s.discoverCall
	if index >= len(s.inventories) {
		index = len(s.inventories) - 1
	}
	s.discoverCall++
	return s.inventories[index], nil
}

func (s *fakeSnapshotSource) RootReadTime(context.Context, string) (time.Time, error) {
	return s.readTime, s.rootErr
}

func (s *fakeSnapshotSource) ReadAt(context.Context, documentInventory, time.Time) (map[string]documentRead, error) {
	return s.reads, s.readErr
}

func TestCompleteSpaceSnapshotReaderRetainsRecursiveMissingParents(t *testing.T) {
	readTime := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	inventory := testInventory("space")
	source := &fakeSnapshotSource{
		inventories: []documentInventory{inventory, inventory},
		readTime:    readTime,
		reads: map[string]documentRead{
			"spaces/space":                          {exists: true, fields: map[string]any{"title": "Family"}},
			"spaces/space/items/missing":            {},
			"spaces/space/items/missing/children/c": {exists: true, fields: map[string]any{"value": int64(1)}},
		},
	}
	reader := CompleteSpaceSnapshotReader{source: source}
	snapshot, err := reader.ReadCompleteSpaceSnapshot(t.Context(), "space")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.CreatedAt != readTime || snapshot.SourceRevision == "" {
		t.Fatalf("snapshot receipt identity: %+v", snapshot)
	}
	content := string(snapshot.Files[0].Content)
	if !strings.Contains(content, "missing:\n        exists: false") || !strings.Contains(content, "value: 1") {
		t.Fatalf("recursive missing parent was not retained:\n%s", content)
	}
}

func TestCompleteSpaceSnapshotReaderFailsClosedOnInventoryDrift(t *testing.T) {
	before := testInventory("space")
	after := before
	after.paths = append(append([]string(nil), before.paths...), "spaces/space/items/new")
	source := &fakeSnapshotSource{
		inventories: []documentInventory{before, after},
		readTime:    time.Now(),
		reads: map[string]documentRead{
			"spaces/space":                          {exists: true},
			"spaces/space/items/missing":            {},
			"spaces/space/items/missing/children/c": {exists: true},
		},
	}
	reader := CompleteSpaceSnapshotReader{source: source}
	if _, err := reader.ReadCompleteSpaceSnapshot(t.Context(), "space"); !errors.Is(err, ErrUnstableSpaceSnapshot) {
		t.Fatalf("expected inventory drift error, got %v", err)
	}
}

func TestCompleteSpaceSnapshotReaderValidatesAndWrapsSourceFailures(t *testing.T) {
	if _, err := NewCompleteSpaceSnapshotReader(nil); err == nil {
		t.Fatal("expected nil Firestore client error")
	}
	if _, err := (*CompleteSpaceSnapshotReader)(nil).ReadCompleteSpaceSnapshot(t.Context(), "space"); err == nil {
		t.Fatal("expected nil reader error")
	}
	reader := CompleteSpaceSnapshotReader{source: &fakeSnapshotSource{inventories: []documentInventory{{}}}}
	if _, err := reader.ReadCompleteSpaceSnapshot(t.Context(), "../space"); err == nil {
		t.Fatal("expected unsafe Space ID error")
	}

	tests := []struct {
		name   string
		source *fakeSnapshotSource
		want   string
	}{
		{name: "discover", source: &fakeSnapshotSource{discoverErr: errors.New("boom")}, want: "discover"},
		{name: "root", source: &fakeSnapshotSource{inventories: []documentInventory{{}}, rootErr: errors.New("boom")}, want: "root"},
		{name: "read", source: &fakeSnapshotSource{inventories: []documentInventory{{}}, readTime: time.Now(), readErr: errors.New("boom")}, want: "complete"},
		{name: "recheck", source: &fakeSnapshotSource{inventories: []documentInventory{{}}, readTime: time.Now(), reads: map[string]documentRead{}, discoverErr: errors.New("boom"), discoverErrAt: 2}, want: "recheck"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := CompleteSpaceSnapshotReader{source: test.source}
			_, err := reader.ReadCompleteSpaceSnapshot(t.Context(), "space")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v, want context %q", err, test.want)
			}
		})
	}
}

func TestFirestoreSnapshotSourceDiscoversRecursiveDocumentsInSortedOrder(t *testing.T) {
	access := &fakeFirestoreAccess{
		root: documentHandle{id: "space"},
		collections: map[string][]collectionHandle{
			"space":   {{id: "z"}, {id: "a"}},
			"a-first": {{id: "children"}},
		},
		documents: map[string][]documentHandle{
			"a":        {{id: "z-last"}, {id: "a-first"}},
			"z":        {{id: "only"}},
			"children": {{id: "child"}},
		},
	}
	source := firestoreSnapshotSource{access: access}
	inventory, err := source.Discover(t.Context(), "space")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"spaces/space",
		"spaces/space/a/a-first",
		"spaces/space/a/a-first/children/child",
		"spaces/space/a/z-last",
		"spaces/space/z/only",
	}
	if !equalStrings(inventory.paths, want) {
		t.Fatalf("paths=%v want=%v", inventory.paths, want)
	}
	if got := inventory.children["spaces/space"]["a"]["a-first"]; got != "spaces/space/a/a-first" {
		t.Fatalf("child relation=%q", got)
	}
}

func TestFirestoreSnapshotSourceReportsDiscoveryFailures(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name   string
		access *fakeFirestoreAccess
		want   string
	}{
		{name: "collections", access: &fakeFirestoreAccess{root: documentHandle{id: "space"}, collectionErr: boom}, want: "subcollections"},
		{name: "documents", access: &fakeFirestoreAccess{root: documentHandle{id: "space"}, collections: map[string][]collectionHandle{"space": {{id: "items"}}}, documentErr: boom}, want: "list documents"},
		{name: "duplicate", access: &fakeFirestoreAccess{
			root:        documentHandle{id: "space"},
			collections: map[string][]collectionHandle{"space": {{id: "items"}}},
			documents:   map[string][]documentHandle{"items": {{id: "same"}, {id: "same"}}},
		}, want: "duplicate"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := (firestoreSnapshotSource{access: test.access}).Discover(t.Context(), "space")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v want context=%q", err, test.want)
			}
		})
	}
}

func TestFirestoreSnapshotSourceRootReadTime(t *testing.T) {
	want := time.Date(2026, 8, 31, 12, 0, 0, 0, time.FixedZone("test", 3600))
	access := &fakeFirestoreAccess{
		root:      documentHandle{id: "space"},
		reads:     map[string]documentRead{"space": {exists: true}},
		readTimes: map[string]time.Time{"space": want},
	}
	source := firestoreSnapshotSource{access: access}
	got, err := source.RootReadTime(t.Context(), "space")
	if err != nil || !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("readTime=%v err=%v", got, err)
	}

	access.reads["space"] = documentRead{}
	if _, err = source.RootReadTime(t.Context(), "space"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing root error=%v", err)
	}
	access.reads["space"] = documentRead{exists: true}
	access.readTimes["space"] = time.Time{}
	if _, err = source.RootReadTime(t.Context(), "space"); err == nil || !strings.Contains(err.Error(), "zero root read time") {
		t.Fatalf("zero read time error=%v", err)
	}
	access.getErr = errors.New("read failed")
	if _, err = source.RootReadTime(t.Context(), "space"); !errors.Is(err, access.getErr) {
		t.Fatalf("read error=%v", err)
	}
}

func TestFirestoreSnapshotSourceReadsInventoryAtOneTime(t *testing.T) {
	readTime := time.Now().UTC()
	access := &fakeFirestoreAccess{
		reads: map[string]documentRead{"space": {exists: true, fields: map[string]any{"name": "Space"}}},
	}
	source := firestoreSnapshotSource{access: access}
	inventory := documentInventory{paths: []string{"spaces/space"}, refs: map[string]documentHandle{"spaces/space": {id: "space"}}}
	reads, err := source.ReadAt(t.Context(), inventory, readTime)
	if err != nil || !reads["spaces/space"].exists || access.gotReadTime == nil || !access.gotReadTime.Equal(readTime) {
		t.Fatalf("reads=%+v readTime=%v err=%v", reads, access.gotReadTime, err)
	}

	missingRef := inventory
	missingRef.refs = map[string]documentHandle{}
	if _, err = source.ReadAt(t.Context(), missingRef, readTime); err == nil || !strings.Contains(err.Error(), "no reference") {
		t.Fatalf("missing reference error=%v", err)
	}
	access.getErr = errors.New("read failed")
	if _, err = source.ReadAt(t.Context(), inventory, readTime); !errors.Is(err, access.getErr) {
		t.Fatalf("read error=%v", err)
	}
}

func TestFirestoreSDKAccessBuildsRootReference(t *testing.T) {
	t.Setenv("FIRESTORE_EMULATOR_HOST", "127.0.0.1:1")
	client, err := firestore.NewClientWithDatabase(t.Context(), "demo-project", "sneat")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	reader, err := NewCompleteSpaceSnapshotReader(client)
	if err != nil || reader == nil {
		t.Fatalf("reader=%v err=%v", reader, err)
	}
	root := (firestoreSDKAccess{client: client}).Root("space")
	if root.id != "space" || root.native == nil || root.native.ID != "space" {
		t.Fatalf("root=%+v", root)
	}
}

func TestConvertValuePreservesFirestoreTypes(t *testing.T) {
	reference := &firestore.DocumentRef{Path: "projects/project/databases/sneat/documents/spaces/space/items/item"}
	values := map[string]any{
		"nil":       nil,
		"bool":      true,
		"string":    "value",
		"integer":   int64(1),
		"float":     float64(1.5),
		"timestamp": time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC),
		"bytes":     []byte{1, 2},
		"reference": reference,
		"geoPoint":  &latlng.LatLng{Latitude: 53.3, Longitude: -6.2},
		"vector32":  firestore.Vector32{1, 2},
		"vector64":  firestore.Vector64{3, 4},
		"array":     []any{int64(1), map[string]any{"nested": true}},
	}
	converted, err := convertMap(values)
	if err != nil {
		t.Fatal(err)
	}
	if got := converted["reference"].(export4ovdb.ReferenceValue).Path; got != "spaces/space/items/item" {
		t.Fatalf("reference path=%q", got)
	}
	if _, ok := converted["timestamp"].(export4ovdb.TimestampValue); !ok {
		t.Fatalf("timestamp type=%T", converted["timestamp"])
	}
	bytesValue := converted["bytes"].(export4ovdb.BytesValue)
	values["bytes"].([]byte)[0] = 9
	if bytesValue.Value[0] != 1 {
		t.Fatal("bytes were not copied")
	}
	if _, ok := converted["geoPoint"].(export4ovdb.GeoPointValue); !ok {
		t.Fatalf("geoPoint type=%T", converted["geoPoint"])
	}
	if _, ok := converted["vector32"].(export4ovdb.Vector32Value); !ok {
		t.Fatalf("vector32 type=%T", converted["vector32"])
	}
	if _, ok := converted["vector64"].(export4ovdb.Vector64Value); !ok {
		t.Fatalf("vector64 type=%T", converted["vector64"])
	}
}

func TestConvertValueRejectsUnsupportedAndInvalidFirestoreTypes(t *testing.T) {
	tests := []any{
		int(1),
		(*firestore.DocumentRef)(nil),
		&firestore.DocumentRef{Path: "not-a-resource-path"},
		(*latlng.LatLng)(nil),
		[]any{make(chan int)},
		map[string]any{"bad": make(chan int)},
	}
	for _, value := range tests {
		if _, err := convertValue(value); err == nil {
			t.Fatalf("expected %T to fail", value)
		}
	}
	if _, err := canonicalDocumentPath("projects/p/databases/d/documents/"); err == nil {
		t.Fatal("expected empty canonical document path to fail")
	}
}

func TestBuildDocumentRequiresEveryDiscoveredRead(t *testing.T) {
	inventory := testInventory("space")
	if _, err := buildDocument(inventory.rootPath, inventory, map[string]documentRead{}); err == nil {
		t.Fatal("expected missing read error")
	}
	if equalStrings([]string{"a"}, []string{"a", "b"}) || equalStrings([]string{"a"}, []string{"b"}) || !equalStrings([]string{"a"}, []string{"a"}) {
		t.Fatal("string inventory equality is incorrect")
	}
}

func testInventory(spaceID string) documentInventory {
	root := "spaces/" + spaceID
	missing := root + "/items/missing"
	child := missing + "/children/c"
	return documentInventory{
		rootPath: root,
		paths:    []string{root, missing, child},
		children: map[string]map[string]map[string]string{
			root:    {"items": {"missing": missing}},
			missing: {"children": {"c": child}},
		},
	}
}
