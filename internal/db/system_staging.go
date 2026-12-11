package db

import (
	"context"
	"errors"
	"slices"

	"github.com/hapyco/dygo/internal/entity/schema"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// StageSystemRows writes uniform bookkeeping rows in the caller's transaction.
// Like SystemMutationSilent, it emits no Hooks or Activity. The caller owns
// the audited parent Record. Business Records must still use ordinary Create.
func StageSystemRows(ctx context.Context, tx pgx.Tx, app, entity string, count int, input func(int) RecordInput) error {
	store := NewRecordStoreWithHookPolicy(tx, RecordMutationHooksNone)
	layout, err := store.recordLayoutByIdentity(ctx, app, entity)
	if err != nil {
		return err
	}
	if !layout.IsSystem || layout.IsPrivate || layout.IsSingle || layout.IsCollection || layout.Tree != nil || len(layout.Collections) != 0 || layout.Naming.Strategy != schema.NamingStrategyRandom {
		return recordError(RecordErrorInvalidRequest, "staging requires a flat system Entity with random naming", map[string]any{"entity": entity}, nil)
	}

	// Resolve repeated parent Links once. Only this silent write shares the
	// lookup map. No Hook or other mutation can run between its rows.
	store.stagingLinks = make(map[linkTarget]int64)
	const batchSize = 512
	for start := 0; start < count; start += batchSize {
		end := min(start+batchSize, count)
		for attempt := 0; ; attempt++ {
			columns, rows, err := store.stagingBatch(ctx, layout, input, start, end)
			if err != nil {
				return err
			}
			// COPY has no ON CONFLICT. Retry just this batch on a random name collision.
			err = pgx.BeginFunc(ctx, tx, func(batch pgx.Tx) error {
				_, err := batch.CopyFrom(ctx, pgx.Identifier{layout.Table}, columns, pgx.CopyFromRows(rows))
				return err
			})
			if err == nil {
				break
			}
			var cause *pgconn.PgError
			if !layout.retryName(attempt) || !errors.As(err, &cause) || cause.Code != "23505" || cause.ConstraintName != constraintName(layout.Table, "name", "key") {
				return classifyRecordDBError(err, entity)
			}
		}
	}
	return nil
}

func (s RecordStore) stagingBatch(ctx context.Context, layout recordLayout, input func(int) RecordInput, start, end int) ([]string, [][]any, error) {
	// COPY occupies the connection. Resolve metadata, Link names and
	// defaults through normal Record conversion before starting it.
	var columns []string
	rows := make([][]any, 0, end-start)
	for i := start; i < end; i++ {
		row := input(i)
		if err := s.prepareRecordInput(ctx, layout, row, nil); err != nil {
			return nil, nil, err
		}
		mutation, err := s.createMutation(ctx, layout, row)
		if err != nil {
			return nil, nil, err
		}
		if columns == nil {
			columns = mutation.Columns
		} else if !slices.Equal(columns, mutation.Columns) {
			return nil, nil, recordError(RecordErrorInvalidRequest, "staged rows must have the same Fields", nil, nil)
		}
		rows = append(rows, mutation.Values)
	}
	return columns, rows, nil
}
