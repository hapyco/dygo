package actions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/dygodata"
	"github.com/hapyco/dygo/internal/entity/fieldtype"
	"github.com/hapyco/dygo/pkg/dygo"
)

// prepareInputs validates definitions when the App starts. Field behavior
// comes from the same registry that supplies Record Field metadata.
func prepareInputs(inputs []dygo.EntityActionInput) ([]dygo.EntityActionInput, error) {
	if inputs == nil {
		return nil, nil
	}
	prepared := make([]dygo.EntityActionInput, len(inputs))
	seen := make(map[string]bool, len(inputs))
	for i, input := range inputs {
		if !fieldtype.IsName(input.Name) || strings.TrimSpace(input.Label) == "" {
			return nil, fmt.Errorf("action input %q needs a kebab-case name and label", input.Name)
		}
		if seen[input.Name] {
			return nil, fmt.Errorf("duplicate action input %q", input.Name)
		}
		seen[input.Name] = true
		switch input.Type {
		case "text", "long-text", "email", "phone", "int", "bigint", "decimal", "currency", "boolean", "date", "datetime", "time", "select", "link":
		default:
			return nil, fmt.Errorf("action input %q uses unsupported field type %q", input.Name, input.Type)
		}
		definition, _ := fieldtype.DefaultDefinition(input.Type)
		options := inputOptions(input)
		if err := definition.Validate(options); err != nil {
			return nil, fmt.Errorf("action input %q options: %w", input.Name, err)
		}
		if input.Default != nil {
			raw, err := json.Marshal(input.Default)
			if err != nil {
				return nil, fmt.Errorf("action input %q default cannot be encoded", input.Name)
			}
			if bytes.Equal(raw, []byte("null")) {
				return nil, fmt.Errorf("action input %q has a null default", input.Name)
			}
			normalized, err := normalizeValue(input, raw)
			if err != nil {
				return nil, fmt.Errorf("action input %q has an invalid default", input.Name)
			}
			// Metadata is parsed by JavaScript. Preserve numeric defaults that
			// can exceed its safe integer and decimal precision.
			if input.Type == "bigint" || input.Type == "decimal" || input.Type == "currency" {
				input.Default = string(normalized)
			} else if input.Type == "boolean" || input.Type == "int" {
				if err := json.Unmarshal(normalized, &input.Default); err != nil {
					return nil, err
				}
			}
		}
		input.ValueKind = definition.Behavior.ValueKind
		input.Studio = dygo.EntityActionInputStudio{Editor: definition.Behavior.StudioEditor, Display: definition.Behavior.StudioDisplay}
		if input.Options != nil {
			optionsCopy := *input.Options
			optionsCopy.Values = append([]string(nil), input.Options.Values...)
			input.Options = &optionsCopy
		}
		prepared[i] = input
	}
	return prepared, nil
}

func inputOptions(input dygo.EntityActionInput) fieldtype.Options {
	if input.Options == nil {
		return fieldtype.Options{}
	}
	return fieldtype.Options{Values: input.Options.Values, App: input.Options.App, Entity: input.Options.Entity}
}

// A nil declaration preserves existing actions that accept app-owned raw JSON.
func validateInput(ctx context.Context, queryer db.RecordQueryer, actor dygo.Actor, app string, fields []dygo.EntityActionInput, raw json.RawMessage) (json.RawMessage, error) {
	if fields == nil {
		return raw, nil
	}
	var values map[string]json.RawMessage
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, dygo.ActionError{Code: "validation_error", Message: "action input must be an object"}
	}
	known := make(map[string]bool, len(fields))
	for _, field := range fields {
		known[field.Name] = true
	}
	for name := range values {
		if !known[name] {
			return nil, inputError(name, "unknown field")
		}
	}
	records := dygodata.NewRecordData(queryer, nil).AsActor(actor)
	for _, field := range fields {
		value, exists := values[field.Name]
		if !exists && field.Default != nil {
			value, _ = json.Marshal(field.Default)
			values[field.Name] = value
			exists = true
		}
		if !exists || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			if field.Required {
				return nil, inputError(field.Name, "required field is missing")
			}
			continue
		}
		normalized, err := normalizeValue(field, value)
		if err != nil {
			return nil, err
		}
		values[field.Name] = normalized
		if field.Type == "link" {
			var name string
			_ = json.Unmarshal(value, &name)
			targetApp := field.Options.App
			if targetApp == "" {
				targetApp = app
			}
			result, err := records.List(ctx, targetApp, field.Options.Entity, dygo.RecordListParams{
				Limit: 1, Filters: []dygo.RecordFilter{{Field: "name", Operator: "eq", Value: name}},
			})
			if err != nil {
				return nil, err
			}
			if len(result.Records) == 0 {
				return nil, inputError(field.Name, "link target is not available")
			}
		}
	}
	return json.Marshal(values)
}

func normalizeValue(field dygo.EntityActionInput, raw json.RawMessage) (json.RawMessage, error) {
	if field.Type == "link" {
		var name string
		if err := json.Unmarshal(raw, &name); err != nil || strings.TrimSpace(name) == "" {
			return nil, inputError(field.Name, "link field must be a Record name")
		}
		return raw, nil
	}
	converted, err := db.ScalarFieldValue(field.Name, field.Type, inputOptions(field), raw)
	if err != nil {
		var recordErr db.RecordError
		if errors.As(err, &recordErr) {
			return nil, inputError(field.Name, recordErr.Message)
		}
		return nil, err
	}
	// Keep exact decimals. Integers and booleans already have their Go types
	// after Record conversion, including values submitted as strings.
	if field.Type == "decimal" || field.Type == "currency" {
		number, err := json.Marshal(json.Number(converted.(string)))
		if err != nil {
			return nil, inputError(field.Name, "field must be a number")
		}
		return number, nil
	}
	value, isText := converted.(string)
	if !isText {
		return json.Marshal(converted)
	}
	if field.Required && strings.TrimSpace(value) == "" {
		return nil, inputError(field.Name, "required field is missing")
	}
	validTime := func(formats ...string) bool {
		for _, format := range formats {
			if _, err := time.Parse(format, value); err == nil {
				return true
			}
		}
		return false
	}
	switch field.Type {
	case "date":
		if !validTime("2006-01-02") {
			return nil, inputError(field.Name, "field must be a valid date")
		}
	case "datetime":
		if !validTime(time.RFC3339Nano, "2006-01-02T15:04", "2006-01-02T15:04:05") {
			return nil, inputError(field.Name, "field must be a valid datetime")
		}
	case "time":
		if !validTime("15:04", "15:04:05", "15:04:05.999999999") {
			return nil, inputError(field.Name, "field must be a valid time")
		}
	}
	return raw, nil
}

func inputError(field, message string) dygo.ActionError {
	return dygo.ActionError{Code: "validation_error", Message: message, Details: map[string]any{"field": field}}
}
