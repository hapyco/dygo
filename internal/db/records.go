package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hapyco/dygo/internal/corevalues"
	"github.com/hapyco/dygo/internal/entity/schema"
	"github.com/hapyco/dygo/internal/recordquery"
	"github.com/hapyco/dygo/internal/recordsecret"
	"github.com/hapyco/dygo/pkg/dygo"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	RecordErrorInvalidRequest      = dygo.RecordErrorInvalidRequest
	RecordErrorValidation          = dygo.RecordErrorValidation
	RecordErrorNotFound            = dygo.RecordErrorNotFound
	RecordErrorConstraintViolation = dygo.RecordErrorConstraintViolation
	RecordErrorPermissionDenied    = dygo.RecordErrorPermissionDenied
	RecordErrorSchemaNotReady      = dygo.RecordErrorSchemaNotReady
	RecordErrorInternal            = dygo.RecordErrorInternal
)

const (
	randomNameRetries = 5

	recordSelectSourceAlias = "_dygo_record"
	// TODO(collections): move row min/max limits into collection field metadata options.
	recordCollectionMaxRows = 500
)

// RecordQueryer is the database behavior needed by the Record store.
type RecordQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// RecordStore reads and mutates Records through persisted Entity metadata.
type RecordStore struct {
	queryer                RecordQueryer
	resolvedLayout         *recordLayout
	stagingLinks           map[linkTarget]int64
	logQueryer             RecordQueryer
	hooks                  *RecordHookRegistry
	allowSystemMutations   bool
	systemApp              string
	scope                  *RecordScope
	treeReadScope          *RecordScope
	treeReadScopeResolver  func(context.Context, RecordQueryer) (RecordScope, error)
	fetchReadScopeResolver func(context.Context, RecordQueryer, string, string) (RecordScope, error)
	requireFetchReadScope  bool
}

// Record is one metadata-backed saved Entity instance.
type Record map[string]any

// RecordInput is the decoded request data for creating or updating a Record.
type RecordInput map[string]json.RawMessage

// RecordListParams controls Record list pagination.
type RecordListParams = recordquery.Params

// RecordFilter is one operator-based Record list filter on a metadata or system field.
type RecordFilter = recordquery.Filter

// RecordSort is one Record list sort term on a metadata or system field.
type RecordSort = recordquery.Sort

// RecordListResult is a page of Records.
type RecordListResult struct {
	Records []Record
	Limit   int
	Offset  int
	Count   int
	Total   int
}

// RecordMutationHookPolicy controls which Record hooks run for a RecordStore mutation.
type RecordMutationHookPolicy string

const (
	// RecordMutationHooksFrameworkOnly runs dygo framework hooks such as Activity, but no app hooks.
	RecordMutationHooksFrameworkOnly RecordMutationHookPolicy = "framework-only"
	// RecordMutationHooksNone suppresses all Record hooks.
	RecordMutationHooksNone RecordMutationHookPolicy = "none"
)

// RecordError reports stable Record runtime failures for API mapping.
type RecordError struct {
	Code    string
	Message string
	Details map[string]any
	Err     error
}

func (e RecordError) Error() string {
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}

func (e RecordError) Unwrap() error {
	return e.Err
}

// IsRecordError reports whether err is a RecordError.
func IsRecordError(err error) bool {
	var recordErr RecordError
	return errors.As(err, &recordErr)
}

// NewRecordStore returns a Record store backed by queryer with framework hooks enabled.
func NewRecordStore(queryer RecordQueryer) RecordStore {
	return NewRecordStoreWithHookPolicy(queryer, RecordMutationHooksFrameworkOnly)
}

// NewRecordStoreWithHookPolicy returns a Record store backed by queryer and an explicit hook policy.
func NewRecordStoreWithHookPolicy(queryer RecordQueryer, policy RecordMutationHookPolicy) RecordStore {
	if policy == RecordMutationHooksNone {
		return NewRecordStoreWithHooks(queryer, nil)
	}
	return NewRecordStoreWithHooks(queryer, DefaultRecordHookRegistry())
}

// NewRecordStoreWithHooks returns a Record store backed by queryer and hooks.
func NewRecordStoreWithHooks(queryer RecordQueryer, hooks *RecordHookRegistry) RecordStore {
	return RecordStore{queryer: queryer, logQueryer: queryer, hooks: hooks}
}

// GetRecord returns one Record by id.
func (s RecordStore) GetRecord(ctx context.Context, entity string, id int64) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	if id <= 0 {
		return nil, invalidRecordIDError(entity)
	}
	layout, err := s.recordLayout(ctx, entity)
	if err != nil {
		return nil, err
	}
	return s.getRecordWithLayout(ctx, layout, id)
}

// GetRecordByIdentity returns one Record by app-scoped Entity identity and id.
func (s RecordStore) GetRecordByIdentity(ctx context.Context, appName string, entity string, id int64) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	if id <= 0 {
		return nil, invalidRecordIDError(recordIdentityName(appName, entity))
	}
	layout, err := s.recordLayoutByIdentity(ctx, appName, entity)
	if err != nil {
		return nil, err
	}
	return s.getRecordWithLayout(ctx, layout, id)
}

// FindRecord returns one Record matching metadata field values.
func (s RecordStore) FindRecord(ctx context.Context, entity string, match RecordInput) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	match = normalizeRecordInput(match)
	if len(match) == 0 {
		return nil, recordError(RecordErrorInvalidRequest, "at least one match field is required", map[string]any{"entity": entity}, nil)
	}
	layout, err := s.recordLayout(ctx, entity)
	if err != nil {
		return nil, err
	}
	return s.findRecordWithLayout(ctx, layout, entity, match)
}

// FindRecordByIdentity returns one Record matching metadata field values for an app-scoped Entity identity.
func (s RecordStore) FindRecordByIdentity(ctx context.Context, appName string, entity string, match RecordInput) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	match = normalizeRecordInput(match)
	identity := recordIdentityName(appName, entity)
	if len(match) == 0 {
		return nil, recordError(RecordErrorInvalidRequest, "at least one match field is required", map[string]any{"entity": identity}, nil)
	}
	layout, err := s.recordLayoutByIdentity(ctx, appName, entity)
	if err != nil {
		return nil, err
	}
	return s.findRecordWithLayout(ctx, layout, identity, match)
}

// GetSingleRecord returns the framework-owned singleton Record for a single Entity.
func (s RecordStore) GetSingleRecord(ctx context.Context, entity string) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	layout, err := s.recordLayout(ctx, entity)
	if err != nil {
		return nil, err
	}
	return s.getSingleRecordWithLayout(ctx, layout)
}

// UpdateSingleRecord partially updates the framework-owned singleton Record for a single Entity.
func (s RecordStore) UpdateSingleRecord(ctx context.Context, entity string, input RecordInput) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	ctx = recordsecret.WithOperation(ctx)
	return s.withRecordMutation(ctx, func(store RecordStore) (Record, error) {
		layout, err := store.recordLayout(ctx, entity)
		if err != nil {
			return nil, err
		}
		if err := store.rejectSystemMutation(layout, "update"); err != nil {
			return nil, err
		}
		record, err := store.getSingleRecordWithLayout(ctx, layout)
		if err != nil {
			return nil, err
		}
		id, err := activityRecordID(record)
		if err != nil {
			return nil, err
		}
		return store.updateRecordWithLayout(ctx, layout, id, input)
	})
}

func (s RecordStore) findRecordWithLayout(ctx context.Context, layout recordLayout, entity string, match RecordInput) (Record, error) {
	if layout.IsCollection {
		return nil, collectionRecordOperationError(layout, "read")
	}
	if err := layout.validateInputFields(match, matchInput); err != nil {
		return nil, err
	}
	mutation, err := s.bindInput(ctx, layout, match)
	if err != nil {
		return nil, err
	}
	clauses := make([]string, 0, len(mutation.Columns))
	for i, column := range mutation.Columns {
		clauses = append(clauses, fmt.Sprintf("%s = %s", quoteIdent(column), mutation.Placeholders[i]))
	}
	where, args := s.scopedWhere(strings.Join(clauses, " AND "), mutation.Values)
	projection := s.readProjection(layout, len(mutation.Values))
	sql := fmt.Sprintf("SELECT %s FROM %s AS %s WHERE %s ORDER BY %s ASC LIMIT 2", projection.selectSQL, quoteIdent(layout.Table), quoteIdent(recordSelectSourceAlias), where, quoteIdent("id"))
	rows, err := s.queryer.Query(ctx, sql, args...)
	if err != nil {
		return nil, classifyRecordDBError(err, entity)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, classifyRecordDBError(err, entity)
		}
		return nil, recordError(RecordErrorNotFound, "record not found", map[string]any{"entity": entity}, nil)
	}
	values, err := rows.Values()
	if err != nil {
		return nil, recordError(RecordErrorInternal, "read record row failed", map[string]any{"entity": entity}, err)
	}
	record, err := projection.recordFromValues(values)
	if err != nil {
		return nil, err
	}
	if rows.Next() {
		return nil, recordError(RecordErrorValidation, "record match is ambiguous", map[string]any{"entity": entity}, nil)
	}
	if err := rows.Err(); err != nil {
		return nil, classifyRecordDBError(err, entity)
	}
	return s.loadRecordCollections(ctx, layout, record)
}

// CreateRecord inserts one Record using Entity metadata.
func (s RecordStore) CreateRecord(ctx context.Context, entity string, input RecordInput) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	ctx = recordsecret.WithOperation(ctx)
	return s.withRecordMutation(ctx, func(store RecordStore) (Record, error) {
		return store.createRecord(ctx, entity, input)
	})
}

// CreateRecordByIdentity inserts one Record using app-scoped Entity identity.
func (s RecordStore) CreateRecordByIdentity(ctx context.Context, appName string, entity string, input RecordInput) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	ctx = recordsecret.WithOperation(ctx)
	return s.withRecordMutation(ctx, func(store RecordStore) (Record, error) {
		return store.createRecordByIdentity(ctx, appName, entity, input)
	})
}

func (s RecordStore) createRecord(ctx context.Context, entity string, input RecordInput) (Record, error) {
	layout, err := s.recordLayout(ctx, entity)
	if err != nil {
		return nil, err
	}
	return s.createRecordWithLayout(ctx, layout, input)
}

func (s RecordStore) createRecordByIdentity(ctx context.Context, appName string, entity string, input RecordInput) (Record, error) {
	layout, err := s.recordLayoutByIdentity(ctx, appName, entity)
	if err != nil {
		return nil, err
	}
	return s.createRecordWithLayout(ctx, layout, input)
}

func (s RecordStore) createRecordWithLayout(ctx context.Context, layout recordLayout, input RecordInput) (Record, error) {
	if err := s.lockTree(ctx, layout); err != nil {
		return nil, err
	}
	if layout.IsSingle {
		return nil, singleRecordOperationError(layout, "create")
	}
	if layout.IsCollection {
		return nil, collectionRecordOperationError(layout, "create")
	}
	if err := s.rejectSystemMutation(layout, "create"); err != nil {
		return nil, err
	}
	input = cloneRecordInput(input)
	hookCtx := newRecordHookContext(RecordBeforeValidate, layout)
	hookCtx.Operation = corevalues.ActivityOperationCreate
	hookCtx.Input = input
	if err := s.runRecordHooks(ctx, hookCtx); err != nil {
		return nil, err
	}
	if err := s.prepareRecordInput(ctx, layout, input, nil); err != nil {
		return nil, err
	}
	hookCtx.Event = RecordValidate
	if err := s.runRecordHooks(ctx, hookCtx); err != nil {
		return nil, err
	}
	hookCtx.Event = RecordBeforeCreate
	if err := s.runRecordHooks(ctx, hookCtx); err != nil {
		return nil, err
	}

	// Validate and BeforeCreate Hooks can change the prepared input.
	if s.hooks != nil {
		if err := layout.validateCreateInput(input); err != nil {
			return nil, err
		}
	}
	if err := s.validateTreeParent(ctx, layout, 0, input); err != nil {
		return nil, err
	}
	record, err := s.insertRecordWithLayout(ctx, layout, input)
	if err != nil {
		return nil, err
	}
	recordID, err := activityRecordID(record)
	if err != nil {
		return nil, err
	}
	if err := s.saveSubmittedCollections(ctx, layout, recordID, input, true); err != nil {
		return nil, err
	}
	record, err = s.loadRecordCollections(ctx, layout, record)
	if err != nil {
		return nil, err
	}
	afterCtx := newRecordHookContext(RecordAfterCreate, layout)
	afterCtx.Operation = corevalues.ActivityOperationCreate
	afterCtx.RecordID = recordID
	afterCtx.Input = input
	afterCtx.NewRecord = record
	afterCtx.Snapshot = record
	if err := s.runRecordHooks(ctx, afterCtx); err != nil {
		return nil, err
	}
	return record, nil
}

func (s RecordStore) insertRecordWithLayout(ctx context.Context, layout recordLayout, input RecordInput) (Record, error) {
	for attempt := 0; ; attempt++ {
		mutation, err := s.createMutation(ctx, layout, input)
		if err != nil {
			return nil, err
		}
		if err := s.validateProposedScope(ctx, layout, mutation, input); err != nil {
			return nil, err
		}
		sql := insertRecordSQL(layout, mutation, attempt) + " RETURNING " + layout.projection.selectSQL
		record, err := s.queryReturningRecord(ctx, layout.projection, sql, mutation.Values, false)
		if err != nil {
			return nil, err
		}
		if record == nil {
			if layout.retryName(attempt) {
				continue
			}
			return nil, recordError(RecordErrorInternal, "record insert returned no rows", map[string]any{"entity": layout.Entity}, nil)
		}
		if s.scope == nil {
			return record, nil
		}
		id, err := activityRecordID(record)
		if err != nil {
			return nil, err
		}
		return s.getRecordWithLayout(ctx, layout, id)
	}
}

func (layout recordLayout) retryName(attempt int) bool {
	return layout.Naming.Strategy == schema.NamingStrategyRandom && attempt < randomNameRetries
}

// Ignore only generated name collisions. The last attempt uses a normal
// INSERT so PostgreSQL reports the actual constraint if retries run out.
func insertRecordSQL(layout recordLayout, mutation recordMutation, attempt int) string {
	sql := fmt.Sprintf("INSERT INTO %s AS %s (%s) VALUES (%s)", quoteIdent(layout.Table), quoteIdent(recordSelectSourceAlias), quoteIdentList(mutation.Columns), strings.Join(mutation.Placeholders, ", "))
	if layout.retryName(attempt) {
		sql += ` ON CONFLICT ("name") DO NOTHING`
	}
	return sql
}

// UpdateRecord partially updates one Record by id.
func (s RecordStore) UpdateRecord(ctx context.Context, entity string, id int64, input RecordInput) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	if id <= 0 {
		return nil, invalidRecordIDError(entity)
	}
	ctx = recordsecret.WithOperation(ctx)
	return s.withRecordMutation(ctx, func(store RecordStore) (Record, error) {
		return store.updateRecord(ctx, entity, id, input)
	})
}

// UpdateRecordByIdentity partially updates one Record by app-scoped Entity identity and id.
func (s RecordStore) UpdateRecordByIdentity(ctx context.Context, appName string, entity string, id int64, input RecordInput) (Record, error) {
	if err := s.requireQueryer(); err != nil {
		return nil, err
	}
	if id <= 0 {
		return nil, invalidRecordIDError(recordIdentityName(appName, entity))
	}
	ctx = recordsecret.WithOperation(ctx)
	return s.withRecordMutation(ctx, func(store RecordStore) (Record, error) {
		return store.updateRecordByIdentity(ctx, appName, entity, id, input)
	})
}

func (s RecordStore) updateRecord(ctx context.Context, entity string, id int64, input RecordInput) (Record, error) {
	layout, err := s.recordLayout(ctx, entity)
	if err != nil {
		return nil, err
	}
	return s.updateRecordWithLayout(ctx, layout, id, input)
}

func (s RecordStore) updateRecordByIdentity(ctx context.Context, appName string, entity string, id int64, input RecordInput) (Record, error) {
	layout, err := s.recordLayoutByIdentity(ctx, appName, entity)
	if err != nil {
		return nil, err
	}
	return s.updateRecordWithLayout(ctx, layout, id, input)
}

func (s RecordStore) updateRecordWithLayout(ctx context.Context, layout recordLayout, id int64, input RecordInput) (Record, error) {
	if err := s.lockTree(ctx, layout); err != nil {
		return nil, err
	}
	if err := s.rejectSystemMutation(layout, "update"); err != nil {
		return nil, err
	}
	input = cloneRecordInput(input)
	oldRecord, err := s.getRecordWithLayoutLock(ctx, layout, id, true)
	if err != nil {
		return nil, err
	}
	hookCtx := newRecordHookContext(RecordBeforeValidate, layout)
	hookCtx.Operation = corevalues.ActivityOperationUpdate
	hookCtx.RecordID = id
	hookCtx.Input = input
	hookCtx.OldRecord = oldRecord
	if err := s.runRecordHooks(ctx, hookCtx); err != nil {
		return nil, err
	}
	if err := s.prepareRecordInput(ctx, layout, input, oldRecord); err != nil {
		return nil, err
	}
	hookCtx.Event = RecordValidate
	if err := s.runRecordHooks(ctx, hookCtx); err != nil {
		return nil, err
	}
	beforeCtx := newRecordHookContext(RecordBeforeUpdate, layout)
	beforeCtx.Operation = corevalues.ActivityOperationUpdate
	beforeCtx.RecordID = id
	beforeCtx.Input = input
	beforeCtx.OldRecord = oldRecord
	if err := s.runRecordHooks(ctx, beforeCtx); err != nil {
		return nil, err
	}
	if err := s.validateTreeParent(ctx, layout, id, input); err != nil {
		return nil, err
	}
	mutation, err := s.updateMutation(ctx, layout, input)
	if err != nil {
		return nil, err
	}

	setClauses := make([]string, 0, len(mutation.Columns)+1)
	for i, column := range mutation.Columns {
		setClauses = append(setClauses, fmt.Sprintf("%s = %s", quoteIdent(column), mutation.Placeholders[i]))
	}
	setClauses = append(setClauses, fmt.Sprintf("%s = now()", quoteIdent("updated_at")))
	args := append([]any(nil), mutation.Values...)
	args = append(args, id)
	where, args := s.scopedWriteWhere(fmt.Sprintf("%s = $%d", quoteIdent("id"), len(args)), args, input)
	scopeOffset := len(args)
	if s.scope != nil {
		scopeOffset -= len(s.scope.Args)
		if proposed := s.proposedUpdatePredicate(layout, mutation, scopeOffset); proposed != "" {
			where += " AND (" + proposed + ")"
		}
	}
	projection := s.readProjection(layout, scopeOffset)
	sql := fmt.Sprintf("UPDATE %s AS %s SET %s WHERE %s RETURNING %s", quoteIdent(layout.Table), quoteIdent(recordSelectSourceAlias), strings.Join(setClauses, ", "), where, projection.selectSQL)
	record, err := s.queryReturningRecord(ctx, projection, sql, args, true)
	if err != nil {
		return nil, err
	}
	recordID, err := activityRecordID(record)
	if err != nil {
		return nil, err
	}
	if err := s.saveSubmittedCollections(ctx, layout, recordID, input, false); err != nil {
		return nil, err
	}
	record, err = s.loadRecordCollections(ctx, layout, record)
	if err != nil {
		return nil, err
	}
	changes := layout.activityChanges(input, oldRecord, record)
	afterCtx := newRecordHookContext(RecordAfterUpdate, layout)
	afterCtx.Operation = corevalues.ActivityOperationUpdate
	afterCtx.RecordID = recordID
	afterCtx.Input = input
	afterCtx.OldRecord = oldRecord
	afterCtx.NewRecord = record
	afterCtx.Changes = changes
	if err := s.runRecordHooks(ctx, afterCtx); err != nil {
		return nil, err
	}
	return record, nil
}

// DeleteRecord hard-deletes one Record by id.
func (s RecordStore) DeleteRecord(ctx context.Context, entity string, id int64) error {
	if err := s.requireQueryer(); err != nil {
		return err
	}
	if id <= 0 {
		return invalidRecordIDError(entity)
	}
	_, err := s.withRecordMutation(ctx, func(store RecordStore) (Record, error) {
		return nil, store.deleteRecord(ctx, entity, id)
	})
	return err
}

// DeleteRecordByIdentity hard-deletes one Record by app-scoped Entity identity and id.
func (s RecordStore) DeleteRecordByIdentity(ctx context.Context, appName string, entity string, id int64) error {
	if err := s.requireQueryer(); err != nil {
		return err
	}
	if id <= 0 {
		return invalidRecordIDError(recordIdentityName(appName, entity))
	}
	_, err := s.withRecordMutation(ctx, func(store RecordStore) (Record, error) {
		return nil, store.deleteRecordByIdentity(ctx, appName, entity, id)
	})
	return err
}

func (s RecordStore) deleteRecord(ctx context.Context, entity string, id int64) error {
	layout, err := s.recordLayout(ctx, entity)
	if err != nil {
		return err
	}
	return s.deleteRecordWithLayout(ctx, layout, entity, id)
}

func (s RecordStore) deleteRecordByIdentity(ctx context.Context, appName string, entity string, id int64) error {
	layout, err := s.recordLayoutByIdentity(ctx, appName, entity)
	if err != nil {
		return err
	}
	return s.deleteRecordWithLayout(ctx, layout, recordIdentityName(appName, entity), id)
}

func (s RecordStore) deleteRecordWithLayout(ctx context.Context, layout recordLayout, entity string, id int64) error {
	if err := s.lockTree(ctx, layout); err != nil {
		return err
	}
	if layout.IsSingle {
		return singleRecordOperationError(layout, "delete")
	}
	if layout.IsCollection {
		return collectionRecordOperationError(layout, "delete")
	}
	if err := s.rejectSystemMutation(layout, "delete"); err != nil {
		return err
	}
	oldRecord, err := s.getRecordWithLayoutLock(ctx, layout, id, true)
	if err != nil {
		return err
	}
	beforeCtx := newRecordHookContext(RecordBeforeDelete, layout)
	beforeCtx.Operation = corevalues.ActivityOperationDelete
	beforeCtx.RecordID = id
	beforeCtx.OldRecord = oldRecord
	if err := s.runRecordHooks(ctx, beforeCtx); err != nil {
		return err
	}
	if err := s.restrictTreeDelete(ctx, layout, id); err != nil {
		return err
	}
	if err := s.deleteRecordCollections(ctx, layout, id); err != nil {
		return err
	}
	where, args := s.scopedWhere(fmt.Sprintf("%s = $1", quoteIdent("id")), []any{id})
	table := quoteIdent(layout.Table)
	if s.scope != nil {
		table += " AS " + quoteIdent(recordSelectSourceAlias)
	}
	tag, err := s.queryer.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE %s", table, where), args...)
	if err != nil {
		return classifyRecordDBError(err, entity)
	}
	if tag.RowsAffected() == 0 {
		return recordError(RecordErrorNotFound, "record not found", map[string]any{"entity": entity, "id": id}, nil)
	}
	recordID, err := activityRecordID(oldRecord)
	if err != nil {
		return err
	}
	afterCtx := newRecordHookContext(RecordAfterDelete, layout)
	afterCtx.Operation = corevalues.ActivityOperationDelete
	afterCtx.RecordID = recordID
	afterCtx.OldRecord = oldRecord
	afterCtx.Snapshot = oldRecord
	if err := s.runRecordHooks(ctx, afterCtx); err != nil {
		return err
	}
	return nil
}

func (s RecordStore) getSingleRecordWithLayout(ctx context.Context, layout recordLayout) (Record, error) {
	if !layout.IsSingle {
		return nil, recordError(RecordErrorInvalidRequest, "entity is not single", map[string]any{"entity": layout.Slug}, nil)
	}
	where, args := s.scopedWhere(fmt.Sprintf("%s = $1", quoteIdent("name")), []any{SingleRecordName(layout.Entity)})
	projection := s.readProjection(layout, 1)
	sql := fmt.Sprintf("SELECT %s FROM %s AS %s WHERE %s", projection.selectSQL, quoteIdent(layout.Table), quoteIdent(recordSelectSourceAlias), where)
	record, err := s.queryReturningRecord(ctx, projection, sql, args, true)
	if err != nil {
		return nil, err
	}
	return s.loadRecordCollections(ctx, layout, record)
}

func (s RecordStore) getRecordWithLayout(ctx context.Context, layout recordLayout, id int64) (Record, error) {
	return s.getRecordWithLayoutLock(ctx, layout, id, false)
}

func (s RecordStore) getRecordWithLayoutLock(ctx context.Context, layout recordLayout, id int64, lock bool) (Record, error) {
	if layout.IsCollection {
		return nil, collectionRecordOperationError(layout, "read")
	}
	where, args := s.scopedWhere(fmt.Sprintf("%s = $1", quoteIdent("id")), []any{id})
	projection := s.readProjection(layout, 1)
	sql := fmt.Sprintf("SELECT %s FROM %s AS %s WHERE %s", projection.selectSQL, quoteIdent(layout.Table), quoteIdent(recordSelectSourceAlias), where)
	if lock {
		// Lock the target before hooks and collection reads so validation and
		// Activity use the exact predecessor of this mutation.
		sql += " FOR UPDATE OF " + quoteIdent(recordSelectSourceAlias)
	}
	record, err := s.queryReturningRecord(ctx, projection, sql, args, true)
	if err != nil {
		var recordErr RecordError
		if errors.As(err, &recordErr) && recordErr.Code == RecordErrorNotFound {
			recordErr.Details = map[string]any{"entity": layout.Entity, "id": id}
			return nil, recordErr
		}
		return nil, err
	}
	return s.loadRecordCollections(ctx, layout, record)
}

func singleRecordOperationError(layout recordLayout, operation string) RecordError {
	return recordError(RecordErrorInvalidRequest, fmt.Sprintf("single Entity records cannot use %s through this endpoint", operation), map[string]any{"entity": layout.Slug, "operation": operation}, nil)
}

func collectionRecordOperationError(layout recordLayout, operation string) RecordError {
	return recordError(RecordErrorInvalidRequest, fmt.Sprintf("collection Entity records cannot use %s through normal record endpoints", operation), map[string]any{"entity": layout.Slug, "operation": operation}, nil)
}

func (s RecordStore) rejectSystemMutation(layout recordLayout, operation string) error {
	if err := s.checkSystemOwner(layout.AppName, layout.Entity, layout.IsSystem); err != nil {
		return err
	}
	if !layout.IsSystem || s.allowSystemMutations {
		return nil
	}
	return systemRecordOperationError(layout, operation)
}

func systemRecordOperationError(layout recordLayout, operation string) RecordError {
	return recordError(RecordErrorInvalidRequest, "system Entity records require a trusted system Record writer", map[string]any{"entity": layout.Slug, "operation": operation}, nil)
}

func (s RecordStore) queryReturningRecord(ctx context.Context, projection recordProjection, sql string, args []any, notFoundWhenEmpty bool) (Record, error) {
	rows, err := s.queryer.Query(ctx, sql, args...)
	if err != nil {
		return nil, classifyRecordDBError(err, projection.entity)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, classifyRecordDBError(err, projection.entity)
		}
		if notFoundWhenEmpty {
			return nil, recordError(RecordErrorNotFound, "record not found", map[string]any{"entity": projection.entity}, nil)
		}
		return nil, nil
	}
	values, err := rows.Values()
	if err != nil {
		return nil, recordError(RecordErrorInternal, "read record row failed", map[string]any{"entity": projection.entity}, err)
	}
	record, err := projection.recordFromValues(values)
	if err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, classifyRecordDBError(err, projection.entity)
	}
	return record, nil
}

func recordIdentityName(appName string, entity string) string {
	return appName + "/" + entity
}

func (s RecordStore) requireQueryer() error {
	if s.queryer == nil {
		return recordError(RecordErrorInternal, "record queryer is required", nil, nil)
	}
	return nil
}

func (s RecordStore) runRecordHooks(ctx context.Context, hookCtx RecordHookContext) error {
	if s.hooks == nil {
		return nil
	}
	hookCtx.Queryer = s.queryer
	hookCtx.LogQueryer = s.logQueryer
	if hookCtx.layout == nil {
		return s.hooks.Run(ctx, hookCtx)
	}
	clean, restore, err := hiddenHookInput(*hookCtx.layout, hookCtx.Input)
	if err != nil {
		return err
	}
	hookCtx.Input = clean
	if err := s.hooks.Run(ctx, hookCtx); err != nil {
		return err
	}
	return restore()
}

func invalidRecordIDError(entity string) error {
	return recordError(RecordErrorInvalidRequest, "record id must be a positive integer", map[string]any{"entity": entity}, nil)
}

func classifyRecordDBError(err error, entity string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42P01", "42703":
			return recordError(RecordErrorSchemaNotReady, "schema is not ready; run dygo db migrate", map[string]any{"entity": entity}, err)
		case "22001", "22003", "22007", "22008", "22P02":
			return recordError(RecordErrorValidation, "invalid field value", map[string]any{"entity": entity}, err)
		case "23505", "23503", "23514", "23502":
			details := map[string]any{"entity": entity}
			if pgErr.ConstraintName != "" {
				details["constraint"] = pgErr.ConstraintName
			}
			return recordError(RecordErrorConstraintViolation, "record violates a database constraint", details, err)
		}
	}
	return recordError(RecordErrorInternal, "record query failed", map[string]any{"entity": entity}, err)
}

func recordError(code string, message string, details map[string]any, err error) RecordError {
	return RecordError{Code: code, Message: message, Details: details, Err: err}
}
