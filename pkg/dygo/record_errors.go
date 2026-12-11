package dygo

import "errors"

// Record error codes are shared by the SDK and the Record HTTP API.
const (
	RecordErrorInvalidRequest      = "invalid_request"
	RecordErrorValidation          = "validation_error"
	RecordErrorNotFound            = "not_found"
	RecordErrorPermissionDenied    = "permission_denied"
	RecordErrorConstraintViolation = "constraint_violation"
	RecordErrorSchemaNotReady      = "schema_not_ready"
	RecordErrorUnavailable         = "service_unavailable"
	RecordErrorInternal            = "internal_error"
)

// RecordError describes a Record operation failure without database internals.
// Details can contain app, entity, field, constraint, id, or record-id.
type RecordError struct {
	Code    string
	Message string
	Details map[string]any
}

func (e RecordError) Error() string { return e.Message }

// IsRecordError reports whether err contains a RecordError with the given code.
func IsRecordError(err error, code string) bool {
	var recordErr RecordError
	return errors.As(err, &recordErr) && recordErr.Code == code
}
