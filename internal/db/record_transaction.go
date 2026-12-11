package db

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// BeginRecordTx shares immutable Entity layouts across a Record transaction and
// its savepoints. A new transaction always sees fresh metadata. Permission
// scopes, Link values, Records and owner checks are never cached here.
func BeginRecordTx(ctx context.Context, conn recordBeginner) (pgx.Tx, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if _, nested := tx.(*recordTx); nested {
		return tx, nil
	}
	return &recordTx{Tx: tx, layouts: make(map[layoutKey]recordLayout)}, nil
}

type recordTx struct {
	pgx.Tx
	layouts map[layoutKey]recordLayout
}

func (tx *recordTx) Begin(ctx context.Context) (pgx.Tx, error) {
	savepoint, err := tx.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &recordTx{Tx: savepoint, layouts: tx.layouts}, nil
}
