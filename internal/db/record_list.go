package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/hapyco/dygo/internal/entity/fieldtype"
	"github.com/hapyco/dygo/internal/recordfilter"
	"github.com/hapyco/dygo/internal/recordquery"
)

// ListRecords returns one deterministic page of Records for entity.
func (s RecordStore) ListRecords(ctx context.Context, entity string, params RecordListParams) (RecordListResult, error) {
	if err := s.requireQueryer(); err != nil {
		return RecordListResult{}, err
	}
	params, err := normalizeRecordListParams(params)
	if err != nil {
		return RecordListResult{}, err
	}
	layout, err := s.recordLayout(ctx, entity)
	if err != nil {
		return RecordListResult{}, err
	}
	return s.listRecords(ctx, layout, entity, params)
}

// ListRecordsByIdentity returns one deterministic page of Records for an app-scoped Entity identity.
func (s RecordStore) ListRecordsByIdentity(ctx context.Context, appName string, entity string, params RecordListParams) (RecordListResult, error) {
	return s.pageByIdentity(ctx, appName, entity, params, pageWithTotal)
}

// ListPageByIdentity reads only the requested rows. SDK callers use Count
// explicitly when they need a total across all pages.
func (s RecordStore) ListPageByIdentity(ctx context.Context, appName string, entity string, params RecordListParams) (RecordListResult, error) {
	return s.pageByIdentity(ctx, appName, entity, params, pageOnly)
}

func (s RecordStore) pageByIdentity(ctx context.Context, appName string, entity string, params RecordListParams, mode pageMode) (RecordListResult, error) {
	if err := s.requireQueryer(); err != nil {
		return RecordListResult{}, err
	}
	params, err := normalizeRecordListParams(params)
	if err != nil {
		return RecordListResult{}, err
	}
	layout, err := s.recordLayoutByIdentity(ctx, appName, entity)
	if err != nil {
		return RecordListResult{}, err
	}
	return s.readPage(ctx, layout, recordIdentityName(appName, entity), params, mode)
}

func (s RecordStore) listRecords(ctx context.Context, layout recordLayout, entity string, params RecordListParams) (RecordListResult, error) {
	return s.readPage(ctx, layout, entity, params, pageWithTotal)
}

type pageMode int

const (
	pageWithTotal pageMode = iota
	pageOnly
	pageForUpdate
)

func (s RecordStore) readPage(ctx context.Context, layout recordLayout, entity string, params RecordListParams, mode pageMode) (RecordListResult, error) {
	if layout.IsSingle {
		return RecordListResult{}, singleRecordOperationError(layout, "list")
	}
	if layout.IsCollection {
		return RecordListResult{}, collectionRecordOperationError(layout, "list")
	}
	query, err := s.listQuery(ctx, layout, params)
	if err != nil {
		return RecordListResult{}, err
	}
	projection := query.Projection
	selectList := projection.selectSQL
	withTotal := mode == pageWithTotal
	source := fmt.Sprintf(" FROM %s AS %s", quoteIdent(layout.Table), quoteIdent(recordSelectSourceAlias))
	if query.Where != "" {
		source += " WHERE " + query.Where
	}
	// Count in the same snapshot. An independent count lets PostgreSQL stop
	// reading the ordered Record columns at the end of this page.
	var countSQL string
	if withTotal {
		countSQL = "SELECT COUNT(*)" + source
		selectList += ", (" + countSQL + ")"
	}
	args := append(query.Args, params.Limit, params.Offset)
	sql := fmt.Sprintf("SELECT %s%s ORDER BY %s LIMIT $%d OFFSET $%d", selectList, source, query.OrderBy, len(args)-1, len(args))
	if mode == pageForUpdate {
		sql += " FOR UPDATE"
	}
	rows, err := s.queryer.Query(ctx, sql, args...)
	if err != nil {
		return RecordListResult{}, classifyRecordDBError(err, entity)
	}
	defer rows.Close()

	records := []Record{}
	dataColumns := len(projection.columns) + len(projection.readFields)
	total := 0
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return RecordListResult{}, recordError(RecordErrorInternal, "read record row failed", map[string]any{"entity": entity}, err)
		}
		if withTotal && len(values) == dataColumns+1 {
			if len(records) == 0 {
				total, err = scanRecordTotal(values[dataColumns], entity)
				if err != nil {
					return RecordListResult{}, err
				}
			}
			values = values[:dataColumns]
		}
		record, err := projection.recordFromValues(values)
		if err != nil {
			return RecordListResult{}, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return RecordListResult{}, classifyRecordDBError(err, entity)
	}
	if withTotal && params.Offset > 0 && len(records) == 0 {
		// An empty page cannot carry the total.
		// Reuse the exact filters, including field and row permissions.
		if err := s.queryer.QueryRow(ctx, countSQL, query.Args...).Scan(&total); err != nil {
			return RecordListResult{}, classifyRecordDBError(err, entity)
		}
	} else if total == 0 {
		total = len(records)
	}
	return RecordListResult{Records: records, Limit: params.Limit, Offset: params.Offset, Count: len(records), Total: total}, nil
}

type recordListQuery struct {
	Projection recordProjection
	Where      string
	OrderBy    string
	Args       []any
}

func scanRecordTotal(value any, entity string) (int, error) {
	switch total := value.(type) {
	case int:
		return total, nil
	case int32:
		return int(total), nil
	case int64:
		if total > int64(math.MaxInt) {
			return 0, recordError(RecordErrorInternal, "record total count is too large", map[string]any{"entity": entity}, nil)
		}
		return int(total), nil
	default:
		return 0, recordError(RecordErrorInternal, "record total count type was invalid", map[string]any{"entity": entity, "type": fmt.Sprintf("%T", value)}, nil)
	}
}

func (s RecordStore) listQuery(ctx context.Context, layout recordLayout, params RecordListParams) (recordListQuery, error) {
	where, args, err := s.listWhere(ctx, layout, params.Filters)
	if err != nil {
		return recordListQuery{}, err
	}
	orderBy, err := layout.listOrderBy(params.Sort)
	if err != nil {
		return recordListQuery{}, err
	}
	projection := s.readProjection(layout, len(args))
	if s.scope != nil {
		fields := queryFilterFields(params.Filters)
		for _, term := range params.Sort {
			fields = append(fields, term.Field)
		}
		where, args = s.scopedReadWhere(where, args, fields)
	}
	return recordListQuery{Projection: projection, Where: where, OrderBy: orderBy, Args: args}, nil
}

func (s RecordStore) listWhere(ctx context.Context, layout recordLayout, filters []RecordFilter) (string, []any, error) {
	if len(filters) == 0 {
		return "", nil, nil
	}
	filters = sortedRecordFilters(filters)
	clauses := make([]string, 0, len(filters))
	args := make([]any, 0, len(filters))
	for _, filter := range filters {
		fieldName := strings.TrimSpace(filter.Field)
		if fieldName == "" {
			return "", nil, recordError(RecordErrorInvalidRequest, "filter field is required", map[string]any{"entity": layout.Entity}, nil)
		}
		path, err := s.recordFieldPath(ctx, layout, fieldName, "filter")
		if err != nil {
			return "", nil, err
		}
		clause, clauseArgs, err := s.recordFilterClause(ctx, layout, path, filter, len(args))
		if err != nil {
			return "", nil, err
		}
		args = append(args, clauseArgs...)
		clauses = append(clauses, clause)
	}
	return strings.Join(clauses, " AND "), args, nil
}

func (s RecordStore) recordFilterClause(ctx context.Context, layout recordLayout, path recordFieldPath, filter RecordFilter, argOffset int) (string, []any, error) {
	field := path.Field
	operator := strings.TrimSpace(filter.Operator)
	if operator == "" {
		return "", nil, recordError(RecordErrorInvalidRequest, "filter operator is required", map[string]any{"entity": layout.Entity, "field": field.Name}, nil)
	}
	if !recordfilter.Supports(field.Type, field.ValueKind, operator) {
		return "", nil, recordError(RecordErrorInvalidRequest, "filter operator is not supported for field", map[string]any{"entity": layout.Entity, "field": field.Name, "operator": operator}, nil)
	}

	column := path.Expression
	switch operator {
	case recordfilter.OperatorEmpty:
		if strings.TrimSpace(filter.Value) != "" {
			return "", nil, recordError(RecordErrorInvalidRequest, "filter value is not supported by this operator", map[string]any{"entity": layout.Entity, "field": field.Name, "operator": operator}, nil)
		}
		if recordFilterUsesBlankString(field) {
			return fmt.Sprintf("(%s IS NULL OR %s = '')", column, column), nil, nil
		}
		return column + " IS NULL", nil, nil
	case recordfilter.OperatorNotEmpty:
		if strings.TrimSpace(filter.Value) != "" {
			return "", nil, recordError(RecordErrorInvalidRequest, "filter value is not supported by this operator", map[string]any{"entity": layout.Entity, "field": field.Name, "operator": operator}, nil)
		}
		if recordFilterUsesBlankString(field) {
			return fmt.Sprintf("(%s IS NOT NULL AND %s <> '')", column, column), nil, nil
		}
		return column + " IS NOT NULL", nil, nil
	case recordfilter.OperatorBetween:
		start, end, err := parseRangeFilterValue(layout, field, filter.Value)
		if err != nil {
			return "", nil, err
		}
		startValue, err := s.recordListValue(ctx, layout, field, start)
		if err != nil {
			return "", nil, err
		}
		endValue, err := s.recordListValue(ctx, layout, field, end)
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("%s BETWEEN %s AND %s", column, recordPlaceholder(argOffset+1, field), recordPlaceholder(argOffset+2, field)), []any{startValue, endValue}, nil
	case recordfilter.OperatorContains, recordfilter.OperatorNotContains:
		value, err := s.recordListValue(ctx, layout, field, filter.Value)
		if err != nil {
			return "", nil, err
		}
		comparator := "ILIKE"
		if operator == recordfilter.OperatorNotContains {
			comparator = "NOT ILIKE"
		}
		return fmt.Sprintf("%s %s '%%' || %s || '%%'", column, comparator, recordPlaceholder(argOffset+1, field)), []any{value}, nil
	default:
		value, err := s.recordListValue(ctx, layout, field, filter.Value)
		if err != nil {
			return "", nil, err
		}
		comparator, ok := recordFilterComparator(operator)
		if !ok {
			return "", nil, recordError(RecordErrorInvalidRequest, "filter operator is not supported for field", map[string]any{"entity": layout.Entity, "field": field.Name, "operator": operator}, nil)
		}
		return fmt.Sprintf("%s %s %s", column, comparator, recordPlaceholder(argOffset+1, field)), []any{value}, nil
	}
}

func recordFilterComparator(operator string) (string, bool) {
	switch operator {
	case recordfilter.OperatorEqual:
		return "=", true
	case recordfilter.OperatorNotEqual:
		return "<>", true
	case recordfilter.OperatorGreaterThan, recordfilter.OperatorAfter:
		return ">", true
	case recordfilter.OperatorGreaterThanOrEqual:
		return ">=", true
	case recordfilter.OperatorLessThan, recordfilter.OperatorBefore:
		return "<", true
	case recordfilter.OperatorLessThanOrEqual:
		return "<=", true
	default:
		return "", false
	}
}

func parseRangeFilterValue(layout recordLayout, field recordField, value string) (string, string, error) {
	start, end, ok := strings.Cut(value, "..")
	start = strings.TrimSpace(start)
	end = strings.TrimSpace(end)
	if !ok || start == "" || end == "" {
		return "", "", recordError(RecordErrorInvalidRequest, "filter range must use start..end", map[string]any{"entity": layout.Entity, "field": field.Name}, nil)
	}
	return start, end, nil
}

func recordFilterUsesBlankString(field recordField) bool {
	return field.ValueKind == fieldtype.ValueString
}

func (l recordLayout) listOrderBy(sortTerms []RecordSort) (string, error) {
	if len(sortTerms) == 0 {
		return quoteIdent("id") + " ASC", nil
	}
	seen := map[string]struct{}{}
	terms := make([]string, 0, len(sortTerms)+1)
	hasID := false
	for _, sortTerm := range sortTerms {
		fieldName := strings.TrimSpace(sortTerm.Field)
		if fieldName == "" {
			return "", recordError(RecordErrorInvalidRequest, "sort field is required", map[string]any{"entity": l.Entity}, nil)
		}
		if _, ok := seen[fieldName]; ok {
			return "", recordError(RecordErrorInvalidRequest, "sort field is duplicated", map[string]any{"entity": l.Entity, "field": fieldName}, nil)
		}
		seen[fieldName] = struct{}{}
		field, err := l.listField(fieldName, "sort")
		if err != nil {
			return "", err
		}
		direction := "ASC"
		if sortTerm.Desc {
			direction = "DESC"
		}
		if field.Name == "id" {
			hasID = true
		}
		terms = append(terms, quoteIdent(field.Column)+" "+direction)
	}
	if !hasID {
		terms = append(terms, quoteIdent("id")+" ASC")
	}
	return strings.Join(terms, ", "), nil
}

func (l recordLayout) listField(name string, operation string) (recordField, error) {
	if field, ok := systemRecordFieldByName(name); ok && field.Listable {
		return field.recordField(), nil
	}
	field, ok := l.FieldByName[name]
	if !ok {
		return recordField{}, recordError(RecordErrorInvalidRequest, "unknown field", map[string]any{"entity": l.Entity, "field": name, "operation": operation}, nil)
	}
	if !field.Storage {
		return recordField{}, recordError(RecordErrorInvalidRequest, "field is not supported by record runtime", map[string]any{"entity": l.Entity, "field": name, "operation": operation}, nil)
	}
	if field.WriteOnly {
		return recordField{}, recordError(RecordErrorInvalidRequest, "write-only field cannot be used in record lists", map[string]any{"entity": l.Entity, "field": name, "operation": operation}, nil)
	}
	if !field.Listable {
		return recordField{}, recordError(RecordErrorInvalidRequest, "field cannot be used in record lists", map[string]any{"entity": l.Entity, "field": name, "operation": operation}, nil)
	}
	return field, nil
}

func (s RecordStore) recordListValue(ctx context.Context, layout recordLayout, field recordField, value string) (any, error) {
	if field.Type == "link" {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, recordError(RecordErrorValidation, "field filter is invalid", map[string]any{"field": field.Name}, err)
		}
		return s.linkValueCodec().storageValue(ctx, layout, field, raw)
	}
	switch field.ValueKind {
	case fieldtype.ValueString:
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, recordError(RecordErrorValidation, "field filter is invalid", map[string]any{"field": field.Name}, err)
		}
		return recordDBValue(field, raw)
	case fieldtype.ValueDate:
		if _, err := time.Parse("2006-01-02", value); err != nil {
			return nil, recordError(RecordErrorValidation, "field must be a date", map[string]any{"field": field.Name}, err)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, recordError(RecordErrorValidation, "field filter is invalid", map[string]any{"field": field.Name}, err)
		}
		return recordDBValue(field, raw)
	case fieldtype.ValueDatetime:
		if _, err := time.Parse(time.RFC3339, value); err != nil {
			return nil, recordError(RecordErrorValidation, "field must be a datetime", map[string]any{"field": field.Name}, err)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, recordError(RecordErrorValidation, "field filter is invalid", map[string]any{"field": field.Name}, err)
		}
		return recordDBValue(field, raw)
	case fieldtype.ValueTime:
		if _, err := time.Parse("15:04:05", value); err != nil {
			return nil, recordError(RecordErrorValidation, "field must be a time", map[string]any{"field": field.Name}, err)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, recordError(RecordErrorValidation, "field filter is invalid", map[string]any{"field": field.Name}, err)
		}
		return recordDBValue(field, raw)
	default:
		return recordDBValue(field, json.RawMessage(value))
	}
}

func normalizeRecordListParams(params RecordListParams) (RecordListParams, error) {
	normalized, err := recordquery.Normalize(params)
	if err != nil {
		return RecordListParams{}, recordQueryError(err)
	}
	return normalized, nil
}

func recordQueryError(err error) error {
	var queryErr recordquery.Error
	if errors.As(err, &queryErr) {
		return recordError(RecordErrorInvalidRequest, queryErr.Message, queryErr.Details, queryErr.Err)
	}
	return recordError(RecordErrorInvalidRequest, err.Error(), nil, err)
}

func sortedRecordFilters(filters []RecordFilter) []RecordFilter {
	sorted := append([]RecordFilter(nil), filters...)
	slices.SortFunc(sorted, compareRecordFilters)
	return sorted
}

func compareRecordFilters(left RecordFilter, right RecordFilter) int {
	if left.Field < right.Field {
		return -1
	}
	if left.Field > right.Field {
		return 1
	}
	if left.Operator < right.Operator {
		return -1
	}
	if left.Operator > right.Operator {
		return 1
	}
	if left.Value < right.Value {
		return -1
	}
	if left.Value > right.Value {
		return 1
	}
	return 0
}
