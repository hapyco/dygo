package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hapyco/dygo/pkg/dygo"
)

func TestPublicRecordErrorHTTPMapping(t *testing.T) {
	for _, test := range []struct {
		err    dygo.RecordError
		status int
	}{
		{dygo.RecordError{Code: dygo.RecordErrorValidation, Message: "field is invalid", Details: map[string]any{"field": "amount"}}, http.StatusUnprocessableEntity},
		{dygo.RecordError{Code: dygo.RecordErrorConstraintViolation, Message: "record violates a database constraint"}, http.StatusConflict},
		{dygo.RecordError{Code: dygo.RecordErrorPermissionDenied, Message: "permission denied"}, http.StatusForbidden},
		{dygo.RecordError{Code: dygo.RecordErrorUnavailable, Message: "record service is unavailable"}, http.StatusServiceUnavailable},
		{dygo.RecordError{Code: dygo.RecordErrorInternal, Message: "secret"}, http.StatusInternalServerError},
	} {
		for name, write := range map[string]func(http.ResponseWriter, error){"action": writeEntityActionError, "file": writeFileError, "import": writeImportError, "record": writeRecordError} {
			t.Run(name+"/"+test.err.Code, func(t *testing.T) {
				response := httptest.NewRecorder()
				write(response, test.err)
				if response.Code != test.status || !strings.Contains(response.Body.String(), test.err.Code) {
					t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
				}
				if test.err.Code == dygo.RecordErrorInternal && strings.Contains(response.Body.String(), "secret") {
					t.Fatal("internal error escaped")
				}
			})
		}
	}
}
