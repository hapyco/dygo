package dygo

import (
	"context"
	"io"
)

// ImportData submits mapped CSV files and reads their outcomes as the action actor.
type ImportData interface {
	Start(context.Context, ImportTarget, io.Reader, ImportOptions) (ImportInfo, error)
	Status(context.Context, int64) (ImportInfo, error)
}

// ImportProgress reads the counters without loading individual row outcomes.
// Existing ImportData implementations can still return a full Status.
func ImportProgress(ctx context.Context, imports ImportData, id int64) (ImportInfo, error) {
	if reader, ok := imports.(interface {
		Progress(context.Context, int64) (ImportInfo, error)
	}); ok {
		return reader.Progress(ctx, id)
	}
	info, err := imports.Status(ctx, id)
	info.Rows = nil
	return info, err
}

// ImportTarget identifies the Entity that receives new Records.
type ImportTarget struct {
	App    string `json:"app"`
	Entity string `json:"entity"`
}

// ImportOptions distinguishes a retry from an intentional repeat upload.
type ImportOptions struct {
	// Reuse this key for retries of one submission. Use a fresh key for a new intent.
	IdempotencyKey string
	// Set this ID only after the user confirms the latest duplicate.
	PreviousImportID int64
}

// ImportInfo describes one Import. Start returns a summary. Status also includes row outcomes.
type ImportInfo struct {
	// Duplicate requires confirmation. Replayed returns an already accepted request.
	Duplicate bool            `json:"duplicate,omitempty"`
	Replayed  bool            `json:"replayed,omitempty"`
	CreatedAt string          `json:"created-at,omitempty"`
	ID        int64           `json:"id"`
	Name      string          `json:"name"`
	Target    ImportTarget    `json:"target"`
	Status    string          `json:"status"`
	TotalRows int             `json:"total-rows"`
	Processed int             `json:"processed-rows"`
	Succeeded int             `json:"succeeded-rows"`
	Failed    int             `json:"failed-rows"`
	Error     string          `json:"error,omitempty"`
	Rows      []ImportRowInfo `json:"rows,omitempty"`
}

// ImportRowInfo reports one durable import row outcome.
type ImportRowInfo struct {
	RowNumber int    `json:"row-number"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	RecordID  int64  `json:"record-id,omitempty"`
}
