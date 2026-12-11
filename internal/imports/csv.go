package imports

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"strings"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/pkg/dygo"
	"github.com/jackc/pgx/v5"
)

func readImportCSV(ctx context.Context, tx pgx.Tx, target dygo.ImportTarget, input io.Reader) ([]string, []json.RawMessage, error) {
	reader := csv.NewReader(input)
	reader.FieldsPerRecord = -1
	headers, err := reader.Read()
	if err != nil {
		return nil, nil, dygo.ActionError{Code: "invalid_request", Message: "CSV header is required"}
	}
	if err := validateHeaders(headers); err != nil {
		return nil, nil, err
	}
	meta, err := db.NewMetadataReader(tx).GetEntityMetaByIdentity(ctx, target.App, target.Entity)
	if err != nil {
		if db.IsMetadataNotFound(err) {
			return nil, nil, dygo.ActionError{Code: "invalid_request", Message: "import Entity was not found"}
		}
		return nil, nil, err
	}
	if meta.IsPrivate || meta.IsSystem || meta.IsSingle || meta.IsCollection {
		return nil, nil, dygo.ActionError{Code: "invalid_request", Message: "this Entity does not support CSV imports"}
	}
	fields := db.MetadataFieldsByName(meta)
	for _, header := range headers {
		field, ok := db.RecordAddressableFieldByName(fields, header)
		// Import Rows persist their source values. Never stage credentials or
		// accept a raw File ID in place of an upload.
		if !ok || field.WriteOnly || !field.Stored || field.Type == "attachment" || len(field.Fetch) > 0 {
			return nil, nil, dygo.ActionError{Code: "invalid_request", Message: "unsupported CSV column", Details: map[string]any{"field": header}}
		}
	}
	// Keep only the encoded payloads. The reader can reuse its row buffer
	// after we have read the header.
	reader.ReuseRecord = true
	row := make(map[string]string, len(headers))
	var rows []json.RawMessage
	for len(rows) < maxImportRows {
		values, readErr := reader.Read()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, nil, dygo.ActionError{Code: "invalid_request", Message: "CSV row is invalid"}
		}
		if len(values) != len(headers) {
			return nil, nil, dygo.ActionError{Code: "invalid_request", Message: "CSV row does not match the header"}
		}
		clear(row)
		for i, header := range headers {
			if values[i] != "" {
				row[header] = values[i]
			}
		}
		data, err := json.Marshal(row)
		if err != nil {
			return nil, nil, err
		}
		rows = append(rows, data)
	}
	if _, err := reader.Read(); err != io.EOF {
		return nil, nil, dygo.ActionError{Code: "invalid_request", Message: "CSV contains too many rows"}
	}
	return headers, rows, nil
}

func validateHeaders(headers []string) error {
	seen := map[string]bool{}
	for i, header := range headers {
		header = strings.TrimSpace(header)
		if header == "" || seen[header] {
			return dygo.ActionError{Code: "invalid_request", Message: "CSV headers must be unique and non-empty"}
		}
		headers[i] = header
		seen[header] = true
	}
	if len(headers) == 0 {
		return dygo.ActionError{Code: "invalid_request", Message: "CSV header is required"}
	}
	return nil
}
