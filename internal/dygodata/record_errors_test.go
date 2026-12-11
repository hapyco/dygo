package dygodata

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/permissions"
	"github.com/hapyco/dygo/pkg/dygo"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestRecordErrorSanitizesDatabaseDetails(t *testing.T) {
	secret := "postgres://user:password@host/private SQL"
	for _, test := range []struct {
		name    string
		err     error
		code    string
		message string
	}{
		{"constraint", db.RecordError{Code: db.RecordErrorConstraintViolation, Message: "record violates a database constraint", Details: map[string]any{"entity": "invoice", "field": "amount", "constraint": "invoice_key", "value": secret}, Err: &pgconn.PgError{Code: "23505", Message: secret}}, dygo.RecordErrorConstraintViolation, "record violates a database constraint"},
		{"connection", db.RecordError{Code: db.RecordErrorInternal, Message: secret, Err: &pgconn.PgError{Code: "08006", Message: secret}}, dygo.RecordErrorUnavailable, "record service is unavailable"},
		{"internal", db.RecordError{Code: db.RecordErrorInternal, Message: secret, Err: errors.New(secret)}, dygo.RecordErrorInternal, "record operation failed"},
		{"permission", permissions.Error{Code: permissions.ErrorDenied, Message: "permission denied", Details: map[string]any{"entity": "invoice", "value": secret}}, dygo.RecordErrorPermissionDenied, "permission denied"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := recordError(fmt.Errorf("wrapped: %w", test.err))
			var problem dygo.RecordError
			if !errors.As(err, &problem) || !dygo.IsRecordError(err, test.code) || problem.Message != test.message {
				t.Fatalf("got %#v, want code %s", err, test.code)
			}
			if strings.Contains(fmt.Sprintf("%+v %s", problem.Details, err), secret) || errors.Unwrap(err) != nil {
				t.Fatalf("error exposed private data: %#v", err)
			}
			if test.name == "constraint" && (problem.Details["field"] != "amount" || problem.Details["constraint"] != "invoice_key") {
				t.Fatalf("safe details were lost: %#v", problem.Details)
			}
		})
	}
	if err := recordError(db.RecordError{Code: db.RecordErrorInternal, Err: context.Canceled}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
	sentinel := errors.New("app hook rejected record")
	if err := recordError(sentinel); !errors.Is(err, sentinel) {
		t.Fatalf("application error = %v", err)
	}
}
