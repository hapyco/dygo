package claim

import (
	"context"

	"github.com/hapyco/dygo/pkg/dygo"
)

// Register prevents decisions from being set when claims are created.
func Register(registry dygo.RecordHookRegistry) error {
	return registry.RegisterEntity("expenses", "claim", dygo.RecordBeforeCreate, "pending-claim", ensurePending)
}

func ensurePending(_ context.Context, hook dygo.RecordHook) error {
	if value, ok := hook.Input["status"]; ok && string(value) != `"Pending"` {
		return dygo.ActionError{Code: "validation_error", Message: "New claims must be pending"}
	}
	return nil
}
