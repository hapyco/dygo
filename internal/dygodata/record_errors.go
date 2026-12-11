package dygodata

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/permissions"
	"github.com/hapyco/dygo/pkg/dygo"
	"github.com/jackc/pgx/v5/pgconn"
)

// recordResult adapts operations whose value already uses the SDK type.
func recordResult[T any](value T, err error) (T, error) {
	return value, recordError(err)
}

// recordError removes database causes at the public SDK boundary. Errors from
// transaction callbacks bypass this adapter and retain their identity.
func recordError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var public dygo.RecordError
	if errors.As(err, &public) {
		return public
	}
	var record db.RecordError
	var permission permissions.Error
	switch {
	case errors.As(err, &record):
		code, message := record.Code, record.Message
		details := record.Details
		if code == db.RecordErrorInternal {
			message = "record operation failed"
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && (pgErr.Code == "23505" || pgErr.Code == "23503" || pgErr.Code == "23514" || pgErr.Code == "23502") {
				code, message = dygo.RecordErrorConstraintViolation, "record violates a database constraint"
				details = map[string]any{"constraint": pgErr.ConstraintName}
			} else if temporary(err) {
				code, message = dygo.RecordErrorUnavailable, "record service is unavailable"
			}
		}
		return dygo.RecordError{Code: code, Message: message, Details: safeRecordDetails(details, code)}
	case errors.As(err, &permission):
		code, message := permission.Code, permission.Message
		if code == permissions.ErrorInternal {
			message = "record permission check failed"
			if temporary(err) {
				code, message = dygo.RecordErrorUnavailable, "record service is unavailable"
			}
		}
		return dygo.RecordError{Code: code, Message: message, Details: safeRecordDetails(permission.Details, code)}
	default:
		if db.IsMetadataNotFound(err) {
			return dygo.RecordError{Code: dygo.RecordErrorNotFound, Message: "entity not found"}
		}
		var pgErr *pgconn.PgError
		var netErr net.Error
		if errors.As(err, &pgErr) || errors.As(err, &netErr) {
			code, message := dygo.RecordErrorInternal, "record operation failed"
			if temporary(err) {
				code, message = dygo.RecordErrorUnavailable, "record service is unavailable"
			}
			return dygo.RecordError{Code: code, Message: message}
		}
		return err
	}
}

func temporary(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "40001", "40P01", "55P03", "57P01", "57P02", "57P03":
			return true
		}
		return strings.HasPrefix(pgErr.Code, "08")
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func safeRecordDetails(details map[string]any, code string) map[string]any {
	if code == dygo.RecordErrorInternal || code == dygo.RecordErrorUnavailable {
		return nil
	}
	var safe map[string]any
	for _, key := range []string{"app", "entity", "field", "constraint", "id", "record-id"} {
		if value, ok := details[key]; ok {
			switch value.(type) {
			case string, int, int32, int64:
				if safe == nil {
					safe = make(map[string]any)
				}
				safe[key] = value
			}
		}
	}
	return safe
}
