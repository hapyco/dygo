package server

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/hapyco/dygo/internal/auth"
	"github.com/hapyco/dygo/pkg/dygo"
)

// ImportStore binds the SDK import service to the authenticated user.
type ImportStore func(dygo.Actor) dygo.ImportData

type importHandler struct{ imports ImportStore }

func registerImportRoutes(router chi.Router, imports ImportStore) {
	router.Post("/imports", (importHandler{imports: imports}).start)
	router.Get("/imports/{id}", (importHandler{imports: imports}).status)
}

func (h importHandler) status(w http.ResponseWriter, r *http.Request) {
	if h.imports == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{Code: "service_unavailable", Message: "import service is unavailable"}})
		return
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		writeImportError(w, dygo.ActionError{Code: "invalid_request", Message: "import id must be positive"})
		return
	}
	imports := h.imports(dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator})
	var info dygo.ImportInfo
	if r.URL.Query().Get("summary") == "true" {
		info, err = dygo.ImportProgress(r.Context(), imports, id)
	} else {
		info, err = imports.Status(r.Context(), id)
	}
	if err != nil {
		writeImportError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: info})
}

func (h importHandler) start(w http.ResponseWriter, r *http.Request) {
	if h.imports == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{Code: "service_unavailable", Message: "import service is unavailable"}})
		return
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeImportError(w, dygo.ActionError{Code: "invalid_request", Message: "multipart CSV body is required"})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeImportError(w, dygo.ActionError{Code: "invalid_request", Message: "multipart CSV file field is required"})
		return
	}
	defer file.Close()
	if !strings.HasSuffix(strings.ToLower(header.Filename), ".csv") && !strings.Contains(strings.ToLower(header.Header.Get("Content-Type")), "csv") {
		writeImportError(w, dygo.ActionError{Code: "invalid_request", Message: "only CSV files are supported"})
		return
	}
	options := dygo.ImportOptions{IdempotencyKey: r.Header.Get("Idempotency-Key")}
	if previous := r.PostFormValue("previous-import"); previous != "" {
		options.PreviousImportID, err = strconv.ParseInt(previous, 10, 64)
		if err != nil || options.PreviousImportID <= 0 {
			writeImportError(w, dygo.ActionError{Code: "invalid_request", Message: "previous-import must be a positive Import ID"})
			return
		}
	}
	actor := dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator}
	target := dygo.ImportTarget{App: r.FormValue("app"), Entity: r.FormValue("entity")}
	info, err := h.imports(actor).Start(r.Context(), target, file, options)
	if err != nil {
		writeImportError(w, err)
		return
	}
	status := http.StatusAccepted
	if info.Duplicate || info.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, dataEnvelope{Data: info})
}

func writeImportError(w http.ResponseWriter, err error) {
	writeActionError(w, err, "import failed")
}
