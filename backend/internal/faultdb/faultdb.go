// Package faultdb wraps a database to reproduce the storage conditions that an
// in-memory database never shows: a failing operation, a retried transaction and
// a concurrent writer. It is for tests only.
package faultdb

import (
	"context"
	"errors"
	"fmt"

	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/dal-go/record/update"
)

// ErrInjected is the error that a failing storage operation returns.
var ErrInjected = errors.New("injected storage failure")

// Failing fails the FailAt-th storage operation performed on it, counting reads
// outside transactions and every operation inside transactions.
type Failing struct {
	dal.DB
	FailAt int
	count  int
}

// Reached reports whether the operation that had to fail was performed.
func (f *Failing) Reached() bool { return f.count >= f.FailAt }

func (f *Failing) next() error {
	if f.count++; f.count == f.FailAt {
		return fmt.Errorf("operation %d: %w", f.count, ErrInjected)
	}
	return nil
}

func (f *Failing) Get(ctx context.Context, rec record.Record) error {
	if err := f.next(); err != nil {
		return err
	}
	return f.DB.Get(ctx, rec)
}

func (f *Failing) ExecuteQueryToRecordsReader(ctx context.Context, q dal.Query) (dal.RecordsReader, error) {
	if err := f.next(); err != nil {
		return nil, err
	}
	return f.DB.ExecuteQueryToRecordsReader(ctx, q)
}

func (f *Failing) RunReadwriteTransaction(ctx context.Context, worker dal.RWTxWorker, opts ...dal.TransactionOption) error {
	return f.DB.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		return worker(ctx, failingTx{ReadwriteTransaction: tx, db: f})
	}, opts...)
}

func (f *Failing) RunReadonlyTransaction(ctx context.Context, worker dal.ROTxWorker, opts ...dal.TransactionOption) error {
	return f.DB.RunReadonlyTransaction(ctx, func(ctx context.Context, tx dal.ReadTransaction) error {
		return worker(ctx, failingReadTx{ReadTransaction: tx, db: f})
	}, opts...)
}

type failingReadTx struct {
	dal.ReadTransaction
	db *Failing
}

func (tx failingReadTx) Get(ctx context.Context, rec record.Record) error {
	if err := tx.db.next(); err != nil {
		return err
	}
	return tx.ReadTransaction.Get(ctx, rec)
}

func (tx failingReadTx) GetMulti(ctx context.Context, records []record.Record) error {
	if err := tx.db.next(); err != nil {
		return err
	}
	return tx.ReadTransaction.GetMulti(ctx, records)
}

type failingTx struct {
	dal.ReadwriteTransaction
	db *Failing
}

func (tx failingTx) Get(ctx context.Context, rec record.Record) error {
	if err := tx.db.next(); err != nil {
		return err
	}
	return tx.ReadwriteTransaction.Get(ctx, rec)
}

func (tx failingTx) GetMulti(ctx context.Context, records []record.Record) error {
	if err := tx.db.next(); err != nil {
		return err
	}
	return tx.ReadwriteTransaction.GetMulti(ctx, records)
}

func (tx failingTx) ExecuteQueryToRecordsReader(ctx context.Context, q dal.Query) (dal.RecordsReader, error) {
	if err := tx.db.next(); err != nil {
		return nil, err
	}
	return tx.ReadwriteTransaction.ExecuteQueryToRecordsReader(ctx, q)
}

func (tx failingTx) Set(ctx context.Context, rec record.Record) error {
	if err := tx.db.next(); err != nil {
		return err
	}
	return tx.ReadwriteTransaction.Set(ctx, rec)
}

func (tx failingTx) Insert(ctx context.Context, rec record.Record, opts ...dal.InsertOption) error {
	if err := tx.db.next(); err != nil {
		return err
	}
	return tx.ReadwriteTransaction.Insert(ctx, rec, opts...)
}

func (tx failingTx) Update(ctx context.Context, key *record.Key, updates []update.Update, preconditions ...dal.Precondition) error {
	if err := tx.db.next(); err != nil {
		return err
	}
	return tx.ReadwriteTransaction.Update(ctx, key, updates, preconditions...)
}

func (tx failingTx) Delete(ctx context.Context, key *record.Key) error {
	if err := tx.db.next(); err != nil {
		return err
	}
	return tx.ReadwriteTransaction.Delete(ctx, key)
}

// Sweep fails the 1st, 2nd, ... storage operation of a run in turn, until the run
// completes without reaching the operation that had to fail. It returns an error
// unless every failure reached the caller and the undisturbed run succeeded.
//
// prepare is called for every attempt: it returns a fresh database and the run.
func Sweep(prepare func() (db dal.DB, run func(db dal.DB) error)) error {
	for step := 1; ; step++ {
		db, run := prepare()
		failing := &Failing{DB: db, FailAt: step}
		err := run(failing)
		if !failing.Reached() {
			if err != nil {
				return fmt.Errorf("undisturbed run failed: %w", err)
			}
			if step == 1 {
				return errors.New("the run performed no storage operation")
			}
			return nil
		}
		if !errors.Is(err, ErrInjected) {
			return fmt.Errorf("storage operation %d failed but the caller got: %v", step, err)
		}
	}
}

var errContention = errors.New("contention")

// Contended runs every read-write transaction twice, as Firestore does after
// contention: the first attempt is rolled back.
type Contended struct{ dal.DB }

func (db Contended) RunReadwriteTransaction(ctx context.Context, worker dal.RWTxWorker, opts ...dal.TransactionOption) error {
	_ = db.DB.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		_ = worker(ctx, tx)
		return errContention
	}, opts...)
	return db.DB.RunReadwriteTransaction(ctx, worker, opts...)
}

// Interleaved calls Before once, just ahead of the At-th read-write transaction
// (0 is the first one), to act as a concurrent writer.
type Interleaved struct {
	dal.DB
	At     int
	Before func()
}

func (db *Interleaved) RunReadwriteTransaction(ctx context.Context, worker dal.RWTxWorker, opts ...dal.TransactionOption) error {
	if db.At--; db.At == -1 {
		db.Before()
	}
	return db.DB.RunReadwriteTransaction(ctx, worker, opts...)
}
