package export4ovdb

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/sneat-co/ovdb/backend/connection4ovdb"
	"gopkg.in/yaml.v3"
)

var snapshotTestTime = time.Date(2026, 8, 31, 12, 34, 56, 123456789, time.FixedZone("test", 2*60*60))

func TestBuildCompleteSpaceSnapshotCanonicalEnvelope(t *testing.T) {
	snapshot, err := BuildCompleteSpaceSnapshot("space-1", Document{Exists: true}, snapshotTestTime)
	if err != nil {
		t.Fatal(err)
	}
	want := "snapshotFormat: sneat.app-firestore-space.v1\nspaceId: space-1\ndocument:\n  exists: true\n  fields: {}\n  collections: {}\n"
	if got := string(snapshot.Files[0].Content); got != want {
		t.Fatalf("canonical snapshot:\n%s\nwant:\n%s", got, want)
	}
	if snapshot.SpaceID != "space-1" || snapshot.SchemaIdentity != SneatAppSpaceExportProfile || snapshot.CreatedAt != snapshotTestTime.UTC() {
		t.Fatalf("snapshot identity: %+v", snapshot)
	}
	if snapshot.SourceRevision == "" || snapshot.SourceRevision != DeterministicSourceRevision(snapshot) {
		t.Fatalf("source revision: %q", snapshot.SourceRevision)
	}
}

func TestBuildCompleteSpaceSnapshotSortsEveryMapAndRetainsMissingParents(t *testing.T) {
	document := Document{
		Exists: true,
		Fields: map[string]any{"z": int64(2), "a": "first"},
		Collections: map[string]map[string]Document{
			"z-collection": {"z-doc": {Exists: true}},
			"a-collection": {
				"z-doc": {Exists: true},
				"a-doc": {Exists: false, Collections: map[string]map[string]Document{
					"children": {"child": {Exists: true, Fields: map[string]any{"name": "kept"}}},
				}},
			},
		},
	}
	one, err := BuildCompleteSpaceSnapshot("space-1", document, snapshotTestTime)
	if err != nil {
		t.Fatal(err)
	}
	two, err := BuildCompleteSpaceSnapshot("space-1", Document{
		Exists:      true,
		Fields:      map[string]any{"a": "first", "z": int64(2)},
		Collections: document.Collections,
	}, snapshotTestTime)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(one.Files[0].Content, two.Files[0].Content) || one.SourceRevision != two.SourceRevision {
		t.Fatal("canonical bytes or revision depend on map insertion order")
	}
	got := string(one.Files[0].Content)
	if strings.Index(got, "a-collection:") > strings.Index(got, "z-collection:") || !strings.Contains(got, "exists: false") || !strings.Contains(got, "name: kept") {
		t.Fatalf("missing deterministic recursive envelope:\n%s", got)
	}
}

func TestBuildCompleteSpaceSnapshotFirestoreValues(t *testing.T) {
	document := Document{Exists: true, Fields: map[string]any{
		"null":        nil,
		"bool":        true,
		"string":      "001",
		"int":         int(1),
		"int8":        int8(2),
		"int16":       int16(3),
		"int32":       int32(4),
		"integer":     int64(7),
		"uint":        uint(5),
		"uint8":       uint8(6),
		"uint16":      uint16(7),
		"uint32":      uint32(8),
		"uint64":      uint64(9),
		"float32":     float32(1.5),
		"float":       float64(7),
		"nan":         math.NaN(),
		"positiveInf": math.Inf(1),
		"negativeInf": math.Inf(-1),
		"array":       []any{"x", int64(1)},
		"emptyArray":  []any{},
		"map":         map[string]any{"b": false, "a": "value"},
		"timestamp":   TimestampValue{Value: snapshotTestTime},
		"bytes":       BytesValue{Value: []byte{0, 1, 2}},
		"reference":   ReferenceValue{Path: "spaces/space-1/items/item-1"},
		"geoPoint":    GeoPointValue{Latitude: 53.34, Longitude: -6.26},
		"vector32":    Vector32Value{Value: []float32{1.25, 2.5}},
		"vector64":    Vector64Value{Value: []float64{3.25, 4.5}},
	}}
	snapshot, err := BuildCompleteSpaceSnapshot("space-1", document, snapshotTestTime)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err = yaml.Unmarshal(snapshot.Files[0].Content, &decoded); err != nil {
		t.Fatal(err)
	}
	doc := decoded["document"].(map[string]any)
	fields := doc["fields"].(map[string]any)
	assertSpecialValue(t, fields["timestamp"], "timestamp", "value", "2026-08-31T10:34:56.123456789Z")
	assertSpecialValue(t, fields["bytes"], "bytes", "value", "AAEC")
	assertSpecialValue(t, fields["reference"], "reference", "path", "spaces/space-1/items/item-1")
	if _, ok := fields["integer"].(int); !ok {
		t.Fatalf("integer lost native YAML type: %T", fields["integer"])
	}
	if _, ok := fields["float"].(float64); !ok {
		t.Fatalf("whole-valued float lost native YAML float type: %T", fields["float"])
	}
}

func assertSpecialValue(t *testing.T, raw any, firestoreType, valueKey string, want any) {
	t.Helper()
	value, ok := raw.(map[string]any)
	if !ok || value[firestoreTypeKey] != firestoreType || value[valueKey] != want {
		t.Fatalf("special value = %#v, want type=%q %s=%#v", raw, firestoreType, valueKey, want)
	}
}

func TestBuildCompleteSpaceSnapshotRejectsLossyOrInvalidInput(t *testing.T) {
	tests := []struct {
		name      string
		spaceID   string
		createdAt time.Time
		document  Document
	}{
		{name: "unsafe Space ID", spaceID: "../space", createdAt: snapshotTestTime, document: Document{Exists: true}},
		{name: "missing creation time", spaceID: "space", document: Document{Exists: true}},
		{name: "missing root", spaceID: "space", createdAt: snapshotTestTime, document: Document{}},
		{name: "unsupported value", spaceID: "space", createdAt: snapshotTestTime, document: Document{Exists: true, Fields: map[string]any{"bad": make(chan int)}}},
		{name: "reserved map", spaceID: "space", createdAt: snapshotTestTime, document: Document{Exists: true, Fields: map[string]any{"bad": map[string]any{firestoreTypeKey: "user-data"}}}},
		{name: "empty timestamp", spaceID: "space", createdAt: snapshotTestTime, document: Document{Exists: true, Fields: map[string]any{"bad": TimestampValue{}}}},
		{name: "invalid reference", spaceID: "space", createdAt: snapshotTestTime, document: Document{Exists: true, Fields: map[string]any{"bad": ReferenceValue{Path: "spaces/space/collection"}}}},
		{name: "absolute reference", spaceID: "space", createdAt: snapshotTestTime, document: Document{Exists: true, Fields: map[string]any{"bad": ReferenceValue{Path: "/spaces/space"}}}},
		{name: "nested array error", spaceID: "space", createdAt: snapshotTestTime, document: Document{Exists: true, Fields: map[string]any{"bad": []any{make(chan int)}}}},
		{name: "nested collection error", spaceID: "space", createdAt: snapshotTestTime, document: Document{Exists: true, Collections: map[string]map[string]Document{"items": {"item": {Exists: true, Fields: map[string]any{"bad": make(chan int)}}}}}},
		{name: "invalid geoPoint", spaceID: "space", createdAt: snapshotTestTime, document: Document{Exists: true, Fields: map[string]any{"bad": GeoPointValue{Latitude: math.Inf(1)}}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := BuildCompleteSpaceSnapshot(test.spaceID, test.document, test.createdAt); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestSnapshotValidateRequiresCanonicalSingleFile(t *testing.T) {
	valid := testSnapshot(t, "space")
	tests := []struct {
		name   string
		mutate func(*Snapshot)
	}{
		{name: "wrong schema", mutate: func(s *Snapshot) { s.SchemaIdentity = "other" }},
		{name: "no creation time", mutate: func(s *Snapshot) { s.CreatedAt = time.Time{} }},
		{name: "no files", mutate: func(s *Snapshot) { s.Files = nil }},
		{name: "extra file", mutate: func(s *Snapshot) { s.Files = append(s.Files, s.Files[0]) }},
		{name: "wrong path", mutate: func(s *Snapshot) { s.Files[0].Path = "sneat/spaces/space/other.yaml" }},
		{name: "empty content", mutate: func(s *Snapshot) { s.Files[0].Content = nil }},
		{name: "invalid YAML", mutate: func(s *Snapshot) { s.Files[0].Content = []byte("[broken") }},
		{name: "wrong format", mutate: func(s *Snapshot) {
			s.Files[0].Content = bytes.Replace(s.Files[0].Content, []byte(SneatAppFirestoreSpaceSnapshotFormat), []byte("other"), 1)
		}},
		{name: "wrong envelope Space", mutate: func(s *Snapshot) {
			s.Files[0].Content = bytes.Replace(s.Files[0].Content, []byte("spaceId: space"), []byte("spaceId: other"), 1)
		}},
		{name: "missing document", mutate: func(s *Snapshot) {
			s.Files[0].Content = []byte("snapshotFormat: sneat.app-firestore-space.v1\nspaceId: space\n")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := valid
			candidate.Files = append([]File(nil), valid.Files...)
			candidate.Files[0].Content = append([]byte(nil), valid.Files[0].Content...)
			test.mutate(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestServiceRejectsSnapshotForDifferentSpace(t *testing.T) {
	connection := &connection4ovdb.Connection{
		ID: "connection", ApplicationID: "app", SpaceIDs: []string{"requested"},
		Onboarding: connection4ovdb.Onboarding{State: connection4ovdb.OnboardingReady},
	}
	service := Service{
		Connections: fakeConn{connection},
		Store:       &fakeStore{},
		Reader:      fakeReader{testSnapshot(t, "different")},
		Provider:    fakeProvider{},
	}
	_, err := service.Start(t.Context(), Request{ApplicationID: "app", ConnectionID: "connection", SpaceID: "requested", IdempotencyKey: "key"})
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected snapshot identity mismatch, got %v", err)
	}
}

func TestDeterministicSourceRevisionIncludesSchemaIdentityAndBytes(t *testing.T) {
	snapshot := testSnapshot(t, "space")
	baseline := DeterministicSourceRevision(snapshot)
	contentChanged := snapshot
	contentChanged.Files = []File{{Path: snapshot.Files[0].Path, Content: append(append([]byte(nil), snapshot.Files[0].Content...), '#')}}
	if DeterministicSourceRevision(contentChanged) == baseline {
		t.Fatal("revision ignored canonical bytes")
	}
	schemaChanged := snapshot
	schemaChanged.SchemaIdentity = "different-qualified-schema"
	if DeterministicSourceRevision(schemaChanged) == baseline {
		t.Fatal("revision ignored schema identity")
	}
	if errors.Is(snapshot.Validate(), ErrSnapshotReaderUnavailable) {
		t.Fatal("unrelated validation error")
	}
}
