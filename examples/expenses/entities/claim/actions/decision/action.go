// Package decision owns the two ways to decide a pending expense claim.
package decision

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hapyco/dygo/pkg/dygo"
)

// Register exposes only the two permitted transitions. The client supplies a
// reason, and the manager's action determines the new status.
func Register(registry dygo.EntityActionRegistry) error {
	for _, decision := range []struct{ label, status string }{{"Approve", "Approved"}, {"Reject", "Rejected"}} {
		definition := dygo.EntityActionDefinition{
			Name: strings.ToLower(decision.label), Label: decision.label, Selection: dygo.ActionSelectionRecord,
			Inputs: []dygo.EntityActionInput{{Name: "reason", Label: "Reason", Type: "long-text", Required: true}},
		}
		if err := registry.RegisterEntity("expenses", "claim", definition, func(ctx context.Context, call dygo.EntityActionCall) (any, error) {
			return decide(ctx, call, decision.status)
		}); err != nil {
			return err
		}
	}
	return nil
}

func decide(ctx context.Context, call dygo.EntityActionCall, status string) (any, error) {
	id := call.RecordIDs[0]
	claim, err := call.Records.Get(ctx, "expenses", "claim", id)
	if err != nil {
		return nil, err
	}
	if claim["status"] != "Pending" {
		return nil, dygo.ActionError{Code: "conflict", Message: "Claim has already been decided"}
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(call.Input, &input); err != nil {
		return nil, err
	}
	employee, err := call.Records.Find(ctx, "expenses", "employee", dygo.RecordInput{"name": text(claim["employee"].(string))})
	if err != nil {
		return nil, err
	}
	updated, err := call.Records.Update(ctx, "expenses", "claim", id, dygo.RecordInput{
		"status": text(status), "decision-note": text(input.Reason),
	})
	if err != nil {
		return nil, err
	}
	_, err = call.Notifications.Send(ctx, dygo.NotificationMessage{
		Recipient:      employee["user"].(string),
		Title:          "Expense claim " + strings.ToLower(status),
		Message:        input.Reason,
		DeepLink:       "/claim/" + claim["name"].(string),
		IdempotencyKey: fmt.Sprintf("expenses:claim-decision:%d", id),
	})
	return updated, err
}

func text(value string) json.RawMessage {
	raw, _ := json.Marshal(value)
	return raw
}
