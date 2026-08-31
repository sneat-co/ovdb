package dal4ovdb

import (
	"context"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
	"testing"
)

func TestExportStoreCRUDAndConflict(t *testing.T) {
	if _, err := NewExportStore(nil); err == nil {
		t.Fatal("expected nil database error")
	}
	db := &connectionStoreFakeDB{values: map[string]any{}}
	s, err := NewExportStore(db)
	if err != nil {
		t.Fatal(err)
	}
	r := &export4ovdb.Receipt{ID: "a:c:s", ApplicationID: "a", ConnectionID: "c", SpaceID: "s", IdempotencyKey: "k", State: export4ovdb.StateCreating}
	if err = s.CreateExport(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if _, err = s.GetExport(context.Background(), "missing"); err != export4ovdb.ErrExportNotFound {
		t.Fatalf("not found=%v", err)
	}
	if _, err = s.GetByIdempotency(context.Background(), "a", "c", "s", "k"); err != nil {
		t.Fatal(err)
	}
	if err = s.CreateExport(context.Background(), r); err != export4ovdb.ErrExportConflict {
		t.Fatalf("conflict=%v", err)
	}
	got, err := s.UpdateExport(context.Background(), "a:c:s", func(v *export4ovdb.Receipt) error { v.State = export4ovdb.StateMerged; return nil })
	if err != nil || got.State != export4ovdb.StateMerged {
		t.Fatalf("update=%+v err=%v", got, err)
	}
	if _, err = s.UpdateExport(context.Background(), "missing", func(*export4ovdb.Receipt) error { return nil }); err != export4ovdb.ErrExportNotFound {
		t.Fatalf("missing update=%v", err)
	}
}
