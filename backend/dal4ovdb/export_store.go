package dal4ovdb

import (
	"context"
	"fmt"
	"github.com/dal-go/dalgo/dal"
	"github.com/dal-go/record"
	"github.com/sneat-co/ovdb/backend/export4ovdb"
)

const exportsCollection = "ovdbSpaceExports"

type ExportStore struct{ db dal.DB }

func NewExportStore(db dal.DB) (*ExportStore, error) {
	if db == nil {
		return nil, fmt.Errorf("DALgo database is required")
	}
	return &ExportStore{db: db}, nil
}
func (s *ExportStore) GetExport(ctx context.Context, id string) (*export4ovdb.Receipt, error) {
	v := new(export4ovdb.Receipt)
	err := s.db.Get(ctx, record.NewRecordWithData(record.NewKeyWithID(exportsCollection, id), v))
	if record.IsNotFound(err) {
		return nil, export4ovdb.ErrExportNotFound
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}
func (s *ExportStore) GetByIdempotency(ctx context.Context, a, c, sp, k string) (*export4ovdb.Receipt, error) {
	return s.GetExport(ctx, a+":"+c+":"+sp)
}
func (s *ExportStore) CreateExport(ctx context.Context, v *export4ovdb.Receipt) error {
	if v == nil {
		return fmt.Errorf("export is required")
	}
	return s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		k := record.NewKeyWithID(exportsCollection, v.ID)
		existing := new(export4ovdb.Receipt)
		if err := tx.Get(ctx, record.NewRecordWithData(k, existing)); err == nil {
			return export4ovdb.ErrExportConflict
		} else if !record.IsNotFound(err) {
			return err
		}
		return tx.Set(ctx, record.NewRecordWithData(k, v))
	})
}
func (s *ExportStore) UpdateExport(ctx context.Context, id string, fn func(*export4ovdb.Receipt) error) (*export4ovdb.Receipt, error) {
	var out *export4ovdb.Receipt
	err := s.db.RunReadwriteTransaction(ctx, func(ctx context.Context, tx dal.ReadwriteTransaction) error {
		v := new(export4ovdb.Receipt)
		k := record.NewKeyWithID(exportsCollection, id)
		r := record.NewRecordWithData(k, v)
		if err := tx.Get(ctx, r); err != nil {
			if record.IsNotFound(err) {
				return export4ovdb.ErrExportNotFound
			}
			return err
		}
		if err := fn(v); err != nil {
			return err
		}
		if err := tx.Set(ctx, r); err != nil {
			return err
		}
		out = v
		return nil
	})
	return out, err
}

var _ export4ovdb.Store = (*ExportStore)(nil)
