package firestore4ovdb

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testDatabase = "projects/demo-project/databases/sneat"

// fakeFirestore serves one Space over the Firestore protocol.
type fakeFirestore struct {
	firestorepb.UnimplementedFirestoreServer
	fields    map[string]*firestorepb.Value
	err       error
	readTimes []time.Time // requested ones
}

var testReadTime = time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)

func (f *fakeFirestore) ListCollectionIds(_ context.Context, request *firestorepb.ListCollectionIdsRequest) (*firestorepb.ListCollectionIdsResponse, error) {
	response := new(firestorepb.ListCollectionIdsResponse)
	if strings.HasSuffix(request.Parent, "/spaces/s1") {
		response.CollectionIds = []string{"items"}
	}
	return response, f.err
}

func (f *fakeFirestore) ListDocuments(_ context.Context, request *firestorepb.ListDocumentsRequest) (*firestorepb.ListDocumentsResponse, error) {
	return &firestorepb.ListDocumentsResponse{Documents: []*firestorepb.Document{{Name: request.Parent + "/items/i1"}}}, f.err
}

// BatchGetDocuments finds the root document only.
func (f *fakeFirestore) BatchGetDocuments(request *firestorepb.BatchGetDocumentsRequest, stream firestorepb.Firestore_BatchGetDocumentsServer) error {
	if f.err != nil {
		return f.err
	}
	if at := request.GetReadTime(); at != nil {
		f.readTimes = append(f.readTimes, at.AsTime())
	}
	now := timestamppb.New(testReadTime)
	for _, name := range request.Documents {
		response := &firestorepb.BatchGetDocumentsResponse{ReadTime: now, Result: &firestorepb.BatchGetDocumentsResponse_Missing{Missing: name}}
		if strings.HasSuffix(name, "/spaces/s1") {
			response.Result = &firestorepb.BatchGetDocumentsResponse_Found{Found: &firestorepb.Document{Name: name, Fields: f.fields, CreateTime: now, UpdateTime: now}}
		}
		if err := stream.Send(response); err != nil {
			return err
		}
	}
	return nil
}

func newFakeFirestore(t *testing.T) (*fakeFirestore, *firestore.Client) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeFirestore{fields: map[string]*firestorepb.Value{"title": {ValueType: &firestorepb.Value_StringValue{StringValue: "Family"}}}}
	server := grpc.NewServer()
	firestorepb.RegisterFirestoreServer(server, fake)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	t.Setenv("FIRESTORE_EMULATOR_HOST", listener.Addr().String())
	client, err := firestore.NewClientWithDatabase(t.Context(), "demo-project", "sneat")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return fake, client
}

func TestSnapshotIsReadOverTheFirestoreProtocol(t *testing.T) {
	fake, client := newFakeFirestore(t)
	reader, err := NewCompleteSpaceSnapshotReader(client)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := reader.ReadCompleteSpaceSnapshot(t.Context(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	content := string(snapshot.Files[0].Content)
	if !strings.Contains(content, "title: Family") || !strings.Contains(content, "i1:\n        exists: false") || !snapshot.CreatedAt.Equal(testReadTime) {
		t.Errorf("snapshot of %v:\n%s", snapshot.CreatedAt, content)
	}
	// Both documents are read as they were when the root was read.
	if len(fake.readTimes) != 2 || !fake.readTimes[0].Equal(testReadTime) || !fake.readTimes[1].Equal(testReadTime) {
		t.Errorf("read times = %v", fake.readTimes)
	}

	fake.fields = map[string]*firestorepb.Value{"owner": {ValueType: &firestorepb.Value_ReferenceValue{ReferenceValue: testDatabase + "/documents/a/b/c"}}}
	_, _, err = firestoreSDKAccess{client: client}.Get(t.Context(), firestoreSDKAccess{client: client}.Root("s1"), nil)
	if err == nil {
		t.Error("a reference to a collection was accepted")
	}
}

func TestFirestoreFailuresReachTheCaller(t *testing.T) {
	fake, client := newFakeFirestore(t)
	access := firestoreSDKAccess{client: client}
	root := access.Root("s1")
	for _, code := range []codes.Code{codes.PermissionDenied, codes.NotFound} { // not found: the database itself
		fake.err = status.Error(code, "refused")
		_, err := access.Collections(t.Context(), root)
		_, errDocuments := access.Documents(t.Context(), collectionHandle{id: "items", native: root.native.Collection("items")})
		_, _, errGet := access.Get(t.Context(), root, nil)
		for what, err := range map[string]error{"collections": err, "documents": errDocuments, "get": errGet} {
			if status.Code(errors.Unwrap(err)) != code && status.Code(err) != code {
				t.Errorf("%s: error = %v, want %v", what, err, code)
			}
		}
	}
}

func TestSnapshotNeedsEveryChild(t *testing.T) {
	inventory := testInventory("space")
	source := &fakeSnapshotSource{inventories: []documentInventory{inventory}, readTime: testReadTime, reads: map[string]documentRead{"spaces/space": {exists: true}}}
	if _, err := (&CompleteSpaceSnapshotReader{source: source}).ReadCompleteSpaceSnapshot(t.Context(), "space"); err == nil || !strings.Contains(err.Error(), "items/missing") {
		t.Errorf("error = %v", err)
	}
}
