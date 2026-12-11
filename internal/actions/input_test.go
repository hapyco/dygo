package actions

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/hapyco/dygo/pkg/dygo"
)

func TestActionInputsUseRecordFieldValidation(t *testing.T) {
	fields, err := prepareInputs([]dygo.EntityActionInput{
		{Name: "reason", Label: "Reason", Type: "long-text", Required: true},
		{Name: "priority", Label: "Priority", Type: "select", Default: "normal", Options: &dygo.EntityActionInputOptions{Values: []string{"normal", "urgent"}}},
		{Name: "amount", Label: "Amount", Type: "decimal"},
		{Name: "quantity", Label: "Quantity", Type: "bigint"},
		{Name: "maximum", Label: "Maximum", Type: "bigint", Default: int64(9223372036854775807)},
		{Name: "rate", Label: "Rate", Type: "decimal", Default: json.Number("123456789012345.678901")},
		{Name: "accepted", Label: "Accepted", Type: "boolean"},
		{Name: "due", Label: "Due", Type: "date"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fields[1].Studio.Editor != "select" || fields[2].ValueKind != "number" {
		t.Fatalf("Field behavior missing from metadata: %+v", fields)
	}
	if fields[4].Default != "9223372036854775807" || fields[5].Default != "123456789012345.678901" {
		t.Fatalf("numeric defaults lost precision: %+v", fields)
	}
	for _, tc := range []struct {
		input, field string
	}{
		{`{}`, "reason"},
		{`{"reason":"  "}`, "reason"},
		{`{"reason":"ok","priority":"bad"}`, "priority"},
		{`{"reason":"ok","amount":"abc"}`, "amount"},
		{`{"reason":"ok","due":"2026-02-31"}`, "due"},
		{`{"reason":"ok","extra":true}`, "extra"},
	} {
		_, err := validateInput(context.Background(), nil, dygo.Actor{}, "", fields, json.RawMessage(tc.input))
		var actionErr dygo.ActionError
		if !errors.As(err, &actionErr) || actionErr.Code != "validation_error" || actionErr.Details["field"] != tc.field {
			t.Errorf("input %s: error = %#v", tc.input, err)
		}
	}
	raw, err := validateInput(context.Background(), nil, dygo.Actor{}, "", fields, json.RawMessage(`{"reason":"ok","amount":"12.5","quantity":"9223372036854775807","accepted":"true","due":"2026-12-01"}`))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil || values["priority"] != "normal" || values["amount"] != 12.5 {
		t.Fatalf("validated values = %s, error = %v", raw, err)
	}
	var typed struct {
		Quantity int64 `json:"quantity"`
		Accepted bool  `json:"accepted"`
	}
	if err := json.Unmarshal(raw, &typed); err != nil || typed.Quantity != 9223372036854775807 || !typed.Accepted {
		t.Fatalf("typed input = %+v, error = %v", typed, err)
	}
	legacy := json.RawMessage(`{"anything":[1,2]}`)
	got, err := validateInput(context.Background(), nil, dygo.Actor{}, "", nil, legacy)
	if err != nil || string(got) != string(legacy) {
		t.Fatalf("legacy input = %s, error = %v", got, err)
	}
}

func TestActionInputDefinitionsRejectInvalidOptionsAndDefaults(t *testing.T) {
	for _, field := range []dygo.EntityActionInput{
		{Name: "stage", Label: "Stage", Type: "select"},
		{Name: "stage", Label: "Stage", Type: "select", Default: "bad", Options: &dygo.EntityActionInputOptions{Values: []string{"good"}}},
		{Name: "owner", Label: "Owner", Type: "link"},
		{Name: "amount", Label: "Amount", Type: "decimal", Default: "bad"},
		{Name: "file", Label: "File", Type: "attachment"},
	} {
		if _, err := prepareInputs([]dygo.EntityActionInput{field}); err == nil {
			t.Errorf("accepted invalid definition %+v", field)
		}
	}
}
