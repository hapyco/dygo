package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/hapyco/dygo/internal/auth"
	"github.com/hapyco/dygo/internal/db"
	filedata "github.com/hapyco/dygo/internal/files"
	"github.com/hapyco/dygo/internal/permissions"
	"github.com/hapyco/dygo/pkg/dygo"
)

type fileHandler struct{ files dygo.FileData }

func registerFileRoutes(router chi.Router, files dygo.FileData) {
	handler := fileHandler{files: files}
	router.Post("/files", handler.upload)
	router.Get("/files/{id}", handler.open)
	router.Delete("/files/{id}", handler.remove)
}

func (h fileHandler) upload(w http.ResponseWriter, r *http.Request) {
	if h.require(w) {
		return
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return
	}
	if err := r.ParseMultipartForm(filedata.MaxFileSize); err != nil {
		writeFileError(w, dygo.ActionError{Code: "invalid_request", Message: "multipart file body is required"})
		return
	}
	part, header, err := r.FormFile("file")
	if err != nil {
		writeFileError(w, dygo.ActionError{Code: "invalid_request", Message: "multipart file field is required"})
		return
	}
	defer part.Close()
	recordIDValue := strings.TrimSpace(r.FormValue("record-id"))
	recordID := int64(0)
	if recordIDValue != "" {
		recordID, err = strconv.ParseInt(recordIDValue, 10, 64)
		if err != nil || recordID <= 0 {
			writeFileError(w, dygo.ActionError{Code: "invalid_request", Message: "record id must be a positive integer"})
			return
		}
	}
	file, err := h.files.AsActor(dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator}).Upload(r.Context(), dygo.FileUpload{
		Filename: header.Filename, ContentType: header.Header.Get("Content-Type"), Size: header.Size, Body: part,
		Target: dygo.FileTarget{App: r.FormValue("app"), Entity: r.FormValue("entity"), RecordID: recordID, Field: r.FormValue("field")},
	})
	if err != nil {
		writeFileError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dataEnvelope{Data: file})
}

func (h fileHandler) open(w http.ResponseWriter, r *http.Request) {
	if h.require(w) {
		return
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return
	}
	id, err := fileID(r)
	if err != nil {
		writeFileError(w, err)
		return
	}
	file, reader, err := h.files.AsActor(dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator}).Open(r.Context(), id)
	if err != nil {
		writeFileError(w, err)
		return
	}
	defer reader.Close()
	contentType := file.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", file.Filename))
	if file.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
	}
	if _, err := io.Copy(w, reader); err != nil {
		return
	}
}

func (h fileHandler) remove(w http.ResponseWriter, r *http.Request) {
	if h.require(w) {
		return
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return
	}
	id, err := fileID(r)
	if err != nil {
		writeFileError(w, err)
		return
	}
	if err := h.files.AsActor(dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator}).Remove(r.Context(), id); err != nil {
		writeFileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h fileHandler) require(w http.ResponseWriter) bool {
	if h.files != nil {
		return false
	}
	writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{Code: "service_unavailable", Message: "file service is unavailable"}})
	return true
}

func fileID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, dygo.ActionError{Code: "invalid_request", Message: "file id must be a positive integer"}
	}
	return id, nil
}

func writeFileError(w http.ResponseWriter, err error) {
	var actionErr dygo.ActionError
	if errors.As(err, &actionErr) {
		status := http.StatusInternalServerError
		switch actionErr.Code {
		case "service_unavailable":
			status = http.StatusServiceUnavailable
		case "invalid_request":
			status = http.StatusBadRequest
		case "not_found":
			status = http.StatusNotFound
		case "permission_denied":
			status = http.StatusForbidden
		case "conflict":
			status = http.StatusConflict
		}
		writeErrorEnvelope(w, status, actionErr.Code, actionErr.Message, actionErr.Details)
		return
	}
	var permissionErr permissions.Error
	if errors.As(err, &permissionErr) {
		writePermissionError(w, err)
		return
	}
	var recordErr db.RecordError
	var publicRecordErr dygo.RecordError
	if errors.As(err, &recordErr) || errors.As(err, &publicRecordErr) {
		writeRecordError(w, err)
		return
	}
	writeErrorEnvelope(w, http.StatusInternalServerError, "internal_error", "file operation failed", nil)
}

// createWithAttachments receives all file parts before opening a transaction.
// ParseMultipartForm spills large parts to disk until the request finishes.
func (h recordHandler) createWithAttachments(w http.ResponseWriter, r *http.Request) {
	meta, ok := recordEntityMeta(r.Context())
	if !ok || h.files == nil {
		writeErrorEnvelope(w, http.StatusServiceUnavailable, "service_unavailable", "attachment creation is unavailable", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, filedata.MaxFileSize+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErrorEnvelope(w, http.StatusRequestEntityTooLarge, "invalid_request", "attachment request is too large", nil)
		} else {
			writeErrorEnvelope(w, http.StatusBadRequest, "invalid_request", "invalid multipart Record", nil)
		}
		return
	}
	form := r.MultipartForm
	defer form.RemoveAll()
	var input dygo.RecordInput
	if len(form.Value) != 1 || len(form.Value["data"]) != 1 || json.Unmarshal([]byte(form.Value["data"][0]), &input) != nil || input == nil {
		writeErrorEnvelope(w, http.StatusBadRequest, "invalid_request", "one JSON data object is required", nil)
		return
	}
	uploads := make(map[string]dygo.FileUpload, len(form.File))
	for name, parts := range form.File {
		if len(parts) != 1 {
			writeErrorEnvelope(w, http.StatusBadRequest, "invalid_request", "only one file per field is allowed", nil)
			return
		}
		header := parts[0]
		part, err := header.Open()
		if err != nil {
			writeFileError(w, err)
			return
		}
		defer part.Close()
		uploads[name] = dygo.FileUpload{Filename: header.Filename, ContentType: header.Header.Get("Content-Type"), Size: header.Size, Body: part}
	}
	user, _ := CurrentUserFromContext(r.Context())
	files := h.files.AsActor(dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator})
	record, err := dygo.CreateWithAttachments(activityRequestContext(r), files, meta.App.Name, meta.Key, input, uploads)
	if err != nil {
		writeFileError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dataEnvelope{Data: record})
}
