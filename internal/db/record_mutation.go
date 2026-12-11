package db

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/hapyco/dygo/internal/entity/schema"
)

type recordMutation struct {
	Columns      []string
	Placeholders []string
	Values       []any
}

func (m *recordMutation) add(field recordField, value any) {
	m.Columns = append(m.Columns, field.Column)
	m.Values = append(m.Values, value)
	m.Placeholders = append(m.Placeholders, recordPlaceholder(len(m.Values), field))
}

func (m *recordMutation) addInteger(column string, value int64) {
	m.add(recordField{Column: column, Type: "bigint"}, value)
}

func (s RecordStore) createMutation(ctx context.Context, layout recordLayout, input RecordInput) (recordMutation, error) {
	mutation, err := s.bindInput(ctx, layout, input)
	if err != nil {
		return recordMutation{}, err
	}
	if actor, ok := ActivityActorFromContext(ctx); ok {
		mutation.addInteger(systemColumnOwnerID, actor.UserID)
	}
	if input[systemFieldName] != nil {
		return mutation, nil
	}
	name, err := s.generateRecordName(ctx, layout, input)
	if err != nil {
		return recordMutation{}, err
	}
	nameField, _ := layout.fieldOrName(systemFieldName)
	mutation.add(nameField, name)
	return mutation, nil
}

func (s RecordStore) updateMutation(ctx context.Context, layout recordLayout, input RecordInput) (recordMutation, error) {
	input = normalizeRecordInput(input)
	if len(input) == 0 {
		return recordMutation{}, recordError(RecordErrorValidation, "at least one field is required", map[string]any{"entity": layout.Entity}, nil)
	}
	if err := layout.validateInputFields(input, updateInput); err != nil {
		return recordMutation{}, err
	}
	return s.bindInput(ctx, layout, input)
}

type inputMode int

const (
	createInput inputMode = iota
	updateInput
	matchInput
)

func (l recordLayout) validateCreateInput(input RecordInput) error {
	if err := l.validateInputFields(input, createInput); err != nil {
		return err
	}
	for _, field := range l.Fields {
		if !field.Required || len(field.Default) > 0 {
			continue
		}
		if field.SystemName {
			// The generated system name column enforces this field.
			continue
		}
		if _, ok := input[field.Name]; !ok {
			return recordError(RecordErrorValidation, "required field is missing", map[string]any{"entity": l.Entity, "field": field.Name}, nil)
		}
	}
	return nil
}

func (l recordLayout) collectionRowInputs(fieldName string, raw json.RawMessage, allowIDs bool) ([]recordCollectionRowInput, error) {
	collection, ok := l.Collections[fieldName]
	if !ok {
		return nil, recordError(RecordErrorInternal, "collection metadata is missing for field", map[string]any{"entity": l.Entity, "field": fieldName}, nil)
	}
	if rawIsNull(raw) {
		return nil, recordError(RecordErrorValidation, "collection field must be an array", map[string]any{"entity": l.Entity, "field": fieldName}, nil)
	}
	var payload []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, recordError(RecordErrorValidation, "collection field must be an array", map[string]any{"entity": l.Entity, "field": fieldName}, err)
	}
	if len(payload) > recordCollectionMaxRows {
		return nil, recordError(RecordErrorValidation, "collection field has too many rows", map[string]any{"entity": l.Entity, "field": fieldName, "max": recordCollectionMaxRows}, nil)
	}
	if collection.Field.Required && len(payload) == 0 {
		return nil, recordError(RecordErrorValidation, "required collection field must include at least one row", map[string]any{"entity": l.Entity, "field": fieldName}, nil)
	}
	rows := make([]recordCollectionRowInput, 0, len(payload))
	seenIDs := map[int64]struct{}{}
	for index, row := range payload {
		if row == nil {
			return nil, recordError(RecordErrorValidation, "collection row must be an object", map[string]any{"entity": l.Entity, "field": fieldName, "row": index + 1}, nil)
		}
		input := make(RecordInput, len(row))
		var rowID int64
		for name, value := range row {
			if name == systemFieldID {
				if rawIsNull(value) {
					continue
				}
				if !allowIDs {
					return nil, recordError(RecordErrorValidation, "collection row id cannot be written on create", map[string]any{"entity": l.Entity, "field": fieldName, "row": index + 1}, nil)
				}
				id, err := collectionRowIDFromRaw(fieldName, value)
				if err != nil {
					return nil, err
				}
				rowID = id
				continue
			}
			if isCollectionRowSystemInput(name) {
				continue
			}
			cloned := make([]byte, len(value))
			copy(cloned, value)
			input[name] = cloned
		}
		if rowID > 0 {
			if _, ok := seenIDs[rowID]; ok {
				return nil, recordError(RecordErrorValidation, "collection row id is duplicated", map[string]any{"entity": l.Entity, "field": fieldName, "row-id": rowID}, nil)
			}
			seenIDs[rowID] = struct{}{}
		}
		rows = append(rows, recordCollectionRowInput{ID: rowID, Ordinal: int64(index + 1), Input: input})
	}
	return rows, nil
}

// prepareRecordInput applies the same metadata invariants to parent and child writes.
func (s RecordStore) prepareRecordInput(ctx context.Context, layout recordLayout, input RecordInput, base Record) error {
	if err := s.applyFetchedFields(ctx, layout, input, base); err != nil {
		return err
	}
	if err := s.validateFilteredLinks(ctx, layout, input, base); err != nil {
		return err
	}
	if base == nil {
		return layout.validateCreateInput(input)
	}
	return layout.validateInputFields(input, updateInput)
}

func (l recordLayout) validateInputFields(input RecordInput, mode inputMode) error {
	for name, raw := range input {
		if mode == matchInput && name == systemFieldName {
			if rawIsNull(raw) {
				return recordError(RecordErrorValidation, "match field cannot be null", map[string]any{"entity": l.Entity, "field": name}, nil)
			}
			continue
		}
		manualName := name == systemFieldName && mode == createInput && l.Naming.Strategy == schema.NamingStrategyManual
		if isSystemRecordField(name) && !manualName {
			return recordError(RecordErrorValidation, "system fields cannot be written", map[string]any{"entity": l.Entity, "field": name}, nil)
		}
		field, ok := l.FieldByName[name]
		if !ok {
			return recordError(RecordErrorValidation, "unknown field", map[string]any{"entity": l.Entity, "field": name}, nil)
		}
		if !field.Storage {
			if field.Type == "collection" && mode != matchInput {
				if _, err := l.collectionRowInputs(name, raw, mode == updateInput); err != nil {
					return err
				}
				continue
			}
			return recordError(RecordErrorValidation, "field is not supported by record runtime", map[string]any{"entity": l.Entity, "field": name}, nil)
		}
		if mode == matchInput && field.Type == "secret" {
			return recordError(RecordErrorValidation, "write-only field cannot be used for matching", map[string]any{"field": name}, nil)
		}
		if rawIsNull(raw) && field.Required {
			return recordError(RecordErrorValidation, "required field cannot be null", map[string]any{"entity": l.Entity, "field": name}, nil)
		}
	}
	return nil
}

// Validation decides which Fields are legal for each operation. All three
// operations encode their values and bind parameters in the same order.
func (s RecordStore) bindInput(ctx context.Context, layout recordLayout, input RecordInput) (recordMutation, error) {
	// Allow space for the generated name and owner on creates.
	size := len(input) + 2
	mutation := recordMutation{
		Columns:      make([]string, 0, size),
		Placeholders: make([]string, 0, size),
		Values:       make([]any, 0, size),
	}
	codec := s.linkValueCodec()
	for _, name := range sortedRecordInputNames(input) {
		field, _ := layout.fieldOrName(name)
		if field.Type == "collection" {
			continue
		}
		value, err := codec.storageValue(ctx, layout, field, input[name])
		if err != nil {
			return recordMutation{}, err
		}
		mutation.add(field, value)
	}
	return mutation, nil
}

func normalizeRecordInput(input RecordInput) RecordInput {
	if input == nil {
		return RecordInput{}
	}
	return input
}

func sortedRecordInputNames(input RecordInput) []string {
	names := make([]string, 0, len(input))
	for name := range input {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
