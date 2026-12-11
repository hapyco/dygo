package db

import (
	"encoding/json"

	"github.com/hapyco/dygo/internal/entity/fieldtype"
)

// ScalarFieldValue applies Record scalar conversion and select validation
// without persisting a Record. Link names need a separate authorized lookup.
func ScalarFieldValue(name, fieldType string, options fieldtype.Options, value json.RawMessage) (any, error) {
	definition, ok := fieldtype.DefaultDefinition(fieldType)
	if !ok {
		return nil, recordError(RecordErrorValidation, "unsupported field type", map[string]any{"field": name}, nil)
	}
	return recordDBValue(recordField{Name: name, Type: fieldType, ValueKind: definition.Behavior.ValueKind, Options: recordFieldOptions{Values: options.Values}}, value)
}
