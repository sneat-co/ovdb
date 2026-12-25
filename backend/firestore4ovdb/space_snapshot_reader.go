// Copyright 2026 Sneat

// Package firestore4ovdb adapts the Firestore SDK to OpenVaultDB's complete
// Space snapshot port. Snapshot encoding remains owned by export4ovdb.
package firestore4ovdb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/genproto/googleapis/type/latlng"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/sneat-co/ovdb/backend/export4ovdb"
)

var ErrUnstableSpaceSnapshot = errors.New("the Firestore Space changed while its document inventory was captured")

type snapshotSource interface {
	Discover(context.Context, string) (documentInventory, error)
	RootReadTime(context.Context, string) (time.Time, error)
	ReadAt(context.Context, documentInventory, time.Time) (map[string]documentRead, error)
}

type documentInventory struct {
	rootPath string
	paths    []string
	refs     map[string]documentHandle
	children map[string]map[string]map[string]string
}

type documentRead struct {
	exists bool
	fields map[string]any
}

type documentHandle struct {
	id     string
	native *firestore.DocumentRef
}

type collectionHandle struct {
	id     string
	native *firestore.CollectionRef
}

type firestoreAccess interface {
	Root(string) documentHandle
	Collections(context.Context, documentHandle) ([]collectionHandle, error)
	Documents(context.Context, collectionHandle) ([]documentHandle, error)
	Get(context.Context, documentHandle, *time.Time) (documentRead, time.Time, error)
}

// CompleteSpaceSnapshotReader captures one stable recursive Firestore document
// inventory around a historical read time and delegates canonical encoding to
// export4ovdb. The inventory is scanned before and after the historical reads;
// drift fails closed so an incomplete export can be retried.
type CompleteSpaceSnapshotReader struct {
	source snapshotSource
}

func NewCompleteSpaceSnapshotReader(client *firestore.Client) (*CompleteSpaceSnapshotReader, error) {
	if client == nil {
		return nil, errors.New("a Firestore client is required")
	}
	return &CompleteSpaceSnapshotReader{source: firestoreSnapshotSource{access: firestoreSDKAccess{client: client}}}, nil
}

func (r *CompleteSpaceSnapshotReader) ReadCompleteSpaceSnapshot(ctx context.Context, spaceID string) (export4ovdb.Snapshot, error) {
	if r == nil || r.source == nil {
		return export4ovdb.Snapshot{}, errors.New("a Firestore snapshot source is required")
	}
	if err := validateSpaceID(spaceID); err != nil {
		return export4ovdb.Snapshot{}, err
	}
	before, err := r.source.Discover(ctx, spaceID)
	if err != nil {
		return export4ovdb.Snapshot{}, fmt.Errorf("discover Firestore Space documents: %w", err)
	}
	readTime, err := r.source.RootReadTime(ctx, spaceID)
	if err != nil {
		return export4ovdb.Snapshot{}, fmt.Errorf("read root Firestore Space document: %w", err)
	}
	reads, err := r.source.ReadAt(ctx, before, readTime)
	if err != nil {
		return export4ovdb.Snapshot{}, fmt.Errorf("read complete Firestore Space snapshot: %w", err)
	}
	after, err := r.source.Discover(ctx, spaceID)
	if err != nil {
		return export4ovdb.Snapshot{}, fmt.Errorf("recheck Firestore Space document inventory: %w", err)
	}
	if !equalStrings(before.paths, after.paths) {
		return export4ovdb.Snapshot{}, ErrUnstableSpaceSnapshot
	}
	root, err := buildDocument(before.rootPath, before, reads)
	if err != nil {
		return export4ovdb.Snapshot{}, err
	}
	return export4ovdb.BuildCompleteSpaceSnapshot(spaceID, root, readTime)
}

type firestoreSnapshotSource struct {
	access firestoreAccess
}

func (s firestoreSnapshotSource) Discover(ctx context.Context, spaceID string) (documentInventory, error) {
	root := s.access.Root(spaceID)
	inventory := documentInventory{
		rootPath: "spaces/" + spaceID,
		refs:     make(map[string]documentHandle),
		children: make(map[string]map[string]map[string]string),
	}
	if err := discoverDocument(ctx, root, inventory.rootPath, &inventory, s.access); err != nil {
		return documentInventory{}, err
	}
	inventory.paths = make([]string, 0, len(inventory.refs))
	for path := range inventory.refs {
		inventory.paths = append(inventory.paths, path)
	}
	sort.Strings(inventory.paths)
	return inventory, nil
}

func discoverDocument(ctx context.Context, document documentHandle, path string, inventory *documentInventory, access firestoreAccess) error {
	if _, exists := inventory.refs[path]; exists {
		return fmt.Errorf("duplicate Firestore document path %q", path)
	}
	inventory.refs[path] = document
	collections, err := access.Collections(ctx, document)
	if err != nil {
		return fmt.Errorf("list subcollections of %s: %w", path, err)
	}
	sort.Slice(collections, func(i, j int) bool { return collections[i].id < collections[j].id })
	for _, collection := range collections {
		documents, listErr := access.Documents(ctx, collection)
		if listErr != nil {
			return fmt.Errorf("list documents in %s/%s: %w", path, collection.id, listErr)
		}
		sort.Slice(documents, func(i, j int) bool { return documents[i].id < documents[j].id })
		for _, child := range documents {
			childPath := path + "/" + collection.id + "/" + child.id
			collectionsByID := inventory.children[path]
			if collectionsByID == nil {
				collectionsByID = make(map[string]map[string]string)
				inventory.children[path] = collectionsByID
			}
			documentsByID := collectionsByID[collection.id]
			if documentsByID == nil {
				documentsByID = make(map[string]string)
				collectionsByID[collection.id] = documentsByID
			}
			documentsByID[child.id] = childPath
			if err = discoverDocument(ctx, child, childPath, inventory, access); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s firestoreSnapshotSource) RootReadTime(ctx context.Context, spaceID string) (time.Time, error) {
	read, readTime, err := s.access.Get(ctx, s.access.Root(spaceID), nil)
	if err != nil {
		return time.Time{}, err
	}
	if !read.exists {
		return time.Time{}, errors.New("root Space document does not exist")
	}
	if readTime.IsZero() {
		return time.Time{}, errors.New("the Firestore API returned a zero root read time")
	}
	return readTime.UTC(), nil
}

func (s firestoreSnapshotSource) ReadAt(ctx context.Context, inventory documentInventory, readTime time.Time) (map[string]documentRead, error) {
	reads := make(map[string]documentRead, len(inventory.paths))
	for _, path := range inventory.paths {
		ref, ok := inventory.refs[path]
		if !ok {
			return nil, fmt.Errorf("the Firestore inventory has no reference for %q", path)
		}
		read, _, err := s.access.Get(ctx, ref, &readTime)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		reads[path] = read
	}
	return reads, nil
}

type firestoreSDKAccess struct {
	client *firestore.Client
}

func (a firestoreSDKAccess) Root(spaceID string) documentHandle {
	return documentHandle{id: spaceID, native: a.client.Collection("spaces").Doc(spaceID)}
}

func (firestoreSDKAccess) Collections(ctx context.Context, document documentHandle) ([]collectionHandle, error) {
	collections, err := document.native.Collections(ctx).GetAll()
	if err != nil {
		return nil, err
	}
	handles := make([]collectionHandle, len(collections))
	for i, collection := range collections {
		handles[i] = collectionHandle{id: collection.ID, native: collection}
	}
	return handles, nil
}

func (firestoreSDKAccess) Documents(ctx context.Context, collection collectionHandle) ([]documentHandle, error) {
	documents, err := collection.native.DocumentRefs(ctx).GetAll()
	if err != nil {
		return nil, err
	}
	handles := make([]documentHandle, len(documents))
	for i, document := range documents {
		handles[i] = documentHandle{id: document.ID, native: document}
	}
	return handles, nil
}

func (firestoreSDKAccess) Get(ctx context.Context, document documentHandle, readTime *time.Time) (documentRead, time.Time, error) {
	ref := document.native
	if readTime != nil {
		ref = ref.WithReadOptions(firestore.ReadTime(*readTime))
	}
	snapshot, err := ref.Get(ctx)
	if status.Code(err) == codes.NotFound && snapshot != nil {
		return documentRead{}, snapshot.ReadTime, nil
	}
	if err != nil {
		return documentRead{}, time.Time{}, err
	}
	// Not Data, which panics on what it cannot decode, such as a reference to a
	// collection.
	var data, fields map[string]any
	if err = snapshot.DataTo(&data); err == nil {
		fields, err = convertMap(data)
	}
	if err != nil {
		return documentRead{}, time.Time{}, err
	}
	return documentRead{exists: true, fields: fields}, snapshot.ReadTime, nil
}

func buildDocument(path string, inventory documentInventory, reads map[string]documentRead) (export4ovdb.Document, error) {
	read, ok := reads[path]
	if !ok {
		return export4ovdb.Document{}, fmt.Errorf("the Firestore snapshot has no read for %q", path)
	}
	document := export4ovdb.Document{Exists: read.exists, Fields: read.fields}
	if childCollections := inventory.children[path]; len(childCollections) > 0 {
		document.Collections = make(map[string]map[string]export4ovdb.Document, len(childCollections))
		for collectionID, children := range childCollections {
			documents := make(map[string]export4ovdb.Document, len(children))
			for documentID, childPath := range children {
				child, err := buildDocument(childPath, inventory, reads)
				if err != nil {
					return export4ovdb.Document{}, err
				}
				documents[documentID] = child
			}
			document.Collections[collectionID] = documents
		}
	}
	return document, nil
}

func convertMap(values map[string]any) (map[string]any, error) {
	converted := make(map[string]any, len(values))
	for key, value := range values {
		item, err := convertValue(value)
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", key, err)
		}
		converted[key] = item
	}
	return converted, nil
}

func convertValue(value any) (any, error) {
	switch value := value.(type) {
	case nil, bool, string, int64, float64:
		return value, nil
	case time.Time:
		return export4ovdb.TimestampValue{Value: value}, nil
	case []byte:
		return export4ovdb.BytesValue{Value: append([]byte(nil), value...)}, nil
	case *firestore.DocumentRef:
		if value == nil {
			return nil, errors.New("the Firestore reference is nil")
		}
		path, err := canonicalDocumentPath(value.Path)
		if err != nil {
			return nil, err
		}
		return export4ovdb.ReferenceValue{Path: path}, nil
	case *latlng.LatLng:
		if value == nil {
			return nil, errors.New("the Firestore geoPoint is nil")
		}
		return export4ovdb.GeoPointValue{Latitude: value.Latitude, Longitude: value.Longitude}, nil
	case firestore.Vector32:
		return export4ovdb.Vector32Value{Value: append([]float32(nil), value...)}, nil
	case firestore.Vector64:
		return export4ovdb.Vector64Value{Value: append([]float64(nil), value...)}, nil
	case []any:
		converted := make([]any, len(value))
		for i, item := range value {
			var err error
			if converted[i], err = convertValue(item); err != nil {
				return nil, fmt.Errorf("array index %d: %w", i, err)
			}
		}
		return converted, nil
	case map[string]any:
		return convertMap(value)
	default:
		return nil, fmt.Errorf("unsupported Firestore value type %T", value)
	}
}

func canonicalDocumentPath(resourcePath string) (string, error) {
	const marker = "/documents/"
	index := strings.Index(resourcePath, marker)
	if index < 0 || index+len(marker) == len(resourcePath) {
		return "", fmt.Errorf("the Firestore reference has non-canonical resource path %q", resourcePath)
	}
	return resourcePath[index+len(marker):], nil
}

func validateSpaceID(spaceID string) error {
	if strings.TrimSpace(spaceID) == "" || strings.ContainsAny(spaceID, "/\\") || strings.Contains(spaceID, "..") {
		return errors.New("space ID is not path-safe")
	}
	return nil
}

func equalStrings(left, right []string) bool {
	return slices.Equal(left, right)
}
