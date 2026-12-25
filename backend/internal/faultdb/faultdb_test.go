package faultdb

import (
	"context"
	"errors"
	"testing"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/dal-go/record/update"
	"github.com/sneat-co/sneat-go-core/sneatcoretesting"
)

type item struct {
	N int `firestore:"n"`
}

func newItem(id string, n int) record.Record {
	return record.NewRecordWithData(record.NewKeyWithID("items", id), &item{N: n})
}

func readItem(t *testing.T, db dal.DB, id string) (n int, found bool) {
	t.Helper()
	rec := newItem(id, 0)
	if err := db.Get(context.Background(), rec); err != nil {
		if record.IsNotFound(err) {
			return 0, false
		}
		t.Fatal(err)
	}
	return rec.Data().(*item).N, true
}

func queryItems(ctx context.Context, session dal.ReadSession) error {
	q := dal.From(dal.NewRootCollectionRef("items", "")).NewQuery().
		SelectIntoRecord(func() record.Record { return newItem("", 0).SetError(nil) })
	_, err := dal.ExecuteQueryAndReadAllToRecords(ctx, q, session)
	return err
}

// everyOperation performs each kind of storage operation once.
func everyOperation(db dal.DB) error {
	ctx := context.Background()
	if err := queryItems(ctx, db); err != nil {
		return err
	}
	if err := db.Get(ctx, newItem("seed", 0)); err != nil {
		return err
	}
	if err := db.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		if err := tx.Get(ctx, newItem("seed", 0)); err != nil {
			return err
		}
		return tx.GetMulti(ctx, []record.Record{newItem("seed", 0)})
	}); err != nil {
		return err
	}
	return db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		if err := queryItems(ctx, tx); err != nil {
			return err
		}
		if err := tx.Get(ctx, newItem("seed", 0)); err != nil {
			return err
		}
		if err := tx.GetMulti(ctx, []record.Record{newItem("seed", 0)}); err != nil {
			return err
		}
		if err := tx.Update(ctx, record.NewKeyWithID("items", "seed"), []update.Update{update.ByFieldName("n", 1)}); err != nil {
			return err
		}
		if err := tx.Insert(ctx, newItem("inserted", 1)); err != nil {
			return err
		}
		if err := tx.Set(ctx, newItem("set", 2)); err != nil {
			return err
		}
		return tx.Delete(ctx, record.NewKeyWithID("items", "seed"))
	})
}

func seededDB(t *testing.T) dal.DB {
	t.Helper()
	db := sneatcoretesting.NewInMemoryTestDB()
	if err := db.RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return tx.Set(ctx, newItem("seed", 0))
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestSweepFailsEveryOperationInTurn(t *testing.T) {
	t.Parallel()
	attempts := 0
	if err := Sweep(func() (dal.DB, func(dal.DB) error) {
		attempts++
		return seededDB(t), everyOperation
	}); err != nil {
		t.Fatal(err)
	}
	if attempts != 12 { // eleven operations, then the undisturbed run
		t.Errorf("attempts = %d", attempts)
	}
}

func TestSweepReportsWrongRuns(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(dal.DB) error{
		"no storage operation": func(dal.DB) error { return nil },
		"swallowed failure":    func(db dal.DB) error { _ = everyOperation(db); return nil },
		"always failing":       func(dal.DB) error { return errors.New("broken run") },
	} {
		if err := Sweep(func() (dal.DB, func(dal.DB) error) { return seededDB(t), run }); err == nil {
			t.Errorf("%s: not reported", name)
		}
	}
}

func TestContendedRunsTheTransactionTwiceAndCommitsOnce(t *testing.T) {
	t.Parallel()
	db, calls := seededDB(t), 0
	if err := (Contended{DB: db}).RunReadwriteTransaction(context.Background(), func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		calls++
		return tx.Insert(ctx, newItem("once", calls))
	}); err != nil {
		t.Fatal(err)
	}
	if n, found := readItem(t, db, "once"); calls != 2 || !found || n != 2 {
		t.Errorf("calls = %d, stored = %d, %v", calls, n, found)
	}
}

func TestInterleavedActsAheadOfTheChosenTransaction(t *testing.T) {
	t.Parallel()
	calls := 0
	var before []int
	db := &Interleaved{DB: seededDB(t), At: 1, Before: func() { before = append(before, calls) }}
	for range 3 {
		if err := db.RunReadwriteTransaction(context.Background(), func(context.Context, dal.ReadwriteTransaction) error {
			calls++
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(before) != 1 || before[0] != 1 {
		t.Errorf("Before ran at %v", before)
	}
}
