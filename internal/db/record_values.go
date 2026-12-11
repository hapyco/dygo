package db

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/hapyco/dygo/internal/auth"
	"github.com/hapyco/dygo/internal/entity/fieldtype"
	"golang.org/x/crypto/bcrypt"
)

func recordDBValue(field recordField, raw json.RawMessage) (any, error) {
	if rawIsNull(raw) {
		return nil, nil
	}
	if len(field.Options.Values) > 0 {
		value, err := jsonStringValue(field, raw)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(field.Options.Values, value) {
			return nil, recordError(RecordErrorValidation, "select value is not allowed", map[string]any{"field": field.Name, "value": value}, nil)
		}
		return value, nil
	}
	switch field.ValueKind {
	case fieldtype.ValueString:
		return jsonStringValue(field, raw)
	case fieldtype.ValuePassword:
		return passwordHashValue(field, raw)
	case fieldtype.ValueInteger:
		return jsonIntValue(field, raw)
	case fieldtype.ValueNumber:
		return jsonNumberStringValue(field, raw)
	case fieldtype.ValueBoolean:
		var value bool
		if err := json.Unmarshal(raw, &value); err != nil {
			var text string
			if stringErr := json.Unmarshal(raw, &text); stringErr != nil {
				return nil, recordError(RecordErrorValidation, "field must be a boolean", map[string]any{"field": field.Name}, err)
			}
			parsed, parseErr := strconv.ParseBool(text)
			if parseErr != nil {
				return nil, recordError(RecordErrorValidation, "field must be a boolean", map[string]any{"field": field.Name}, parseErr)
			}
			value = parsed
		}
		return value, nil
	case fieldtype.ValueDate, fieldtype.ValueDatetime, fieldtype.ValueTime:
		return jsonStringValue(field, raw)
	case fieldtype.ValueJSON:
		if !json.Valid(raw) {
			return nil, recordError(RecordErrorValidation, "field must be valid JSON", map[string]any{"field": field.Name}, nil)
		}
		return string(raw), nil
	default:
		return nil, recordError(RecordErrorValidation, "field type is not supported by record runtime", map[string]any{"field": field.Name, "type": field.Type}, nil)
	}
}

func jsonStringValue(field recordField, raw json.RawMessage) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", recordError(RecordErrorValidation, "field must be a string", map[string]any{"field": field.Name}, err)
	}
	return value, nil
}

func passwordHashValue(field recordField, raw json.RawMessage) (string, error) {
	value, err := jsonStringValue(field, raw)
	if err != nil {
		return "", err
	}
	hash, err := auth.HashPassword(value)
	if err != nil {
		message := "password is invalid"
		if errors.Is(err, auth.ErrPasswordEmpty) {
			message = "password must not be empty"
		} else if errors.Is(err, bcrypt.ErrPasswordTooLong) {
			message = "password is too long"
		}
		return "", recordError(RecordErrorValidation, message, map[string]any{"field": field.Name}, err)
	}
	return hash, nil
}

func jsonIntValue(field recordField, raw json.RawMessage) (int64, error) {
	number, err := jsonNumberValue(field, raw)
	if err != nil {
		return 0, err
	}
	bits := 64
	if field.Type == "int" {
		bits = 32
	}
	value, err := strconv.ParseInt(number.String(), 10, bits)
	if err != nil {
		return 0, recordError(RecordErrorValidation, "field must be an integer", map[string]any{"field": field.Name}, err)
	}
	return value, nil
}

func jsonNumberStringValue(field recordField, raw json.RawMessage) (string, error) {
	number, err := jsonNumberValue(field, raw)
	if err != nil {
		return "", err
	}
	return number.String(), nil
}

func jsonNumberValue(field recordField, raw json.RawMessage) (json.Number, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return "", recordError(RecordErrorValidation, "field must be a number", map[string]any{"field": field.Name}, err)
	}
	number, ok := value.(json.Number)
	if !ok {
		text, textOK := value.(string)
		if !textOK {
			return "", recordError(RecordErrorValidation, "field must be a number", map[string]any{"field": field.Name}, nil)
		}
		number = json.Number(text)
	}
	if _, err := strconv.ParseFloat(number.String(), 64); err != nil {
		return "", recordError(RecordErrorValidation, "field must be a number", map[string]any{"field": field.Name}, err)
	}
	return number, nil
}

func recordPlaceholder(index int, field recordField) string {
	placeholder := "$" + strconv.Itoa(index)
	if definition, ok := fieldtype.DefaultDefinition(field.Type); ok && definition.Behavior.PlaceholderCast != "" {
		return placeholder + "::" + definition.Behavior.PlaceholderCast
	}
	return placeholder
}

func collectionSystemMutationField(name string, column string) recordField {
	return recordField{Name: name, Type: "bigint", Column: column, Storage: true, ValueKind: fieldtype.ValueInteger}
}

func collectionRowIDFromRaw(fieldName string, raw json.RawMessage) (int64, error) {
	id, err := jsonIntValue(recordField{Name: systemFieldID, Type: "bigint", ValueKind: fieldtype.ValueInteger}, raw)
	if err != nil {
		return 0, err
	}
	if id <= 0 {
		return 0, recordError(RecordErrorValidation, "collection row id must be a positive integer", map[string]any{"field": fieldName, "row-id": id}, nil)
	}
	return id, nil
}

func isCollectionRowSystemInput(name string) bool {
	switch name {
	case systemFieldName, systemFieldCreatedAt, systemFieldUpdatedAt, systemFieldOwner,
		"created_at", "updated_at",
		"parent-entity-id", systemColumnParentEntityID,
		"parent-record-id", systemColumnParentRecordID,
		"parent-field-id", systemColumnParentFieldID,
		systemColumnOrdinal:
		return true
	default:
		return false
	}
}

func (column recordColumn) decode(value any) any {
	if value == nil {
		return nil
	}
	switch typed := value.(type) {
	case []byte:
		if column.valueKind == fieldtype.ValueJSON {
			var decoded any
			if err := json.Unmarshal(typed, &decoded); err == nil {
				return decoded
			}
		}
		return string(typed)
	case string:
		if column.valueKind == fieldtype.ValueJSON {
			var decoded any
			if err := json.Unmarshal([]byte(typed), &decoded); err == nil {
				return decoded
			}
		}
		return typed
	case time.Time:
		switch column.fieldType {
		case "date":
			return typed.Format("2006-01-02")
		case "time":
			return typed.Format("15:04:05")
		case "datetime":
			return normalizeDatetimeValue(typed)
		default:
			if column.valueKind == fieldtype.ValueDatetime {
				return normalizeDatetimeValue(typed)
			}
			return typed
		}
	default:
		return typed
	}
}

func normalizeDatetimeValue(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func rawIsNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}
