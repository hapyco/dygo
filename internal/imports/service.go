// Package imports provides the durable CSV import foundation.
package imports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/dygodata"
	jobstore "github.com/hapyco/dygo/internal/jobs/store"
	"github.com/hapyco/dygo/internal/permissions"
	"github.com/hapyco/dygo/pkg/dygo"
	"github.com/jackc/pgx/v5"
)

const (
	coreApp       = "core"
	importEntity  = "import"
	rowEntity     = "import-row"
	maxImportRows = 50000
)

type connection interface {
	db.RecordQueryer
	jobstore.Beginner
}

type service struct {
	conn  connection
	actor dygo.Actor
}

// NewService binds the same SDK service to an HTTP session or action transaction.
func NewService(conn connection, actor dygo.Actor) dygo.ImportData {
	return service{conn: conn, actor: actor}
}

func (s service) Start(ctx context.Context, target dygo.ImportTarget, input io.Reader, options dygo.ImportOptions) (dygo.ImportInfo, error) {
	tx, err := db.BeginRecordTx(ctx, s.conn)
	if err != nil {
		return dygo.ImportInfo{}, importError(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	info, err := s.start(ctx, tx, target, input, options)
	if err != nil {
		return dygo.ImportInfo{}, importError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return dygo.ImportInfo{}, importError(err)
	}
	return info, nil
}

// Keep private driver and metadata errors out of App handlers.
func importError(err error) error {
	switch err.(type) {
	case dygo.ActionError, dygo.RecordError:
		return err
	}
	if permissions.IsDenied(err) {
		return dygo.ActionError{Code: "permission_denied", Message: "permission denied"}
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return dygo.ActionError{Code: "internal_error", Message: "import failed"}
}

func (s service) start(ctx context.Context, tx pgx.Tx, target dygo.ImportTarget, input io.Reader, options dygo.ImportOptions) (dygo.ImportInfo, error) {
	actor := s.actor
	target.App = strings.TrimSpace(target.App)
	target.Entity = strings.TrimSpace(target.Entity)
	if target.App == "" || target.Entity == "" || input == nil {
		return dygo.ImportInfo{}, dygo.ActionError{Code: "invalid_request", Message: "CSV input and target Entity are required"}
	}
	if err := permissions.NewChecker(tx).Authorize(ctx, dygo.PermissionRequest{Actor: actor, Resource: dygo.Resource{Kind: dygo.ResourceEntity, App: target.App, Name: target.Entity}, Action: permissions.ActionCreate}); err != nil {
		return dygo.ImportInfo{}, err
	}
	headers, rows, err := readImportCSV(ctx, tx, target, input)
	if err != nil {
		return dygo.ImportInfo{}, err
	}
	records := dygodata.NewRecordData(tx, nil).WithAppScope(coreApp).WithActionActor(actor)
	identity := identifySubmission(actor.UserID, target, headers, rows, options.IdempotencyKey)
	previous, err := identity.previous(ctx, tx, records, options.PreviousImportID)
	if err != nil || previous.ID != 0 {
		return previous, err
	}
	headersJSON, _ := json.Marshal(headers)
	inputRecord := dygo.RecordInput{
		"app":            jsonString(target.App),
		"entity":         jsonString(target.Entity),
		"status":         jsonString("queued"),
		"actor":          jsonString(actor.Email),
		"headers":        headersJSON,
		"fingerprint":    jsonString(identity.fingerprint),
		"total-rows":     jsonInt(int64(len(rows))),
		"processed-rows": jsonInt(0),
		"succeeded-rows": jsonInt(0),
		"failed-rows":    jsonInt(0),
	}
	if identity.requestHash != "" {
		inputRecord["request-hash"] = jsonString(identity.requestHash)
	}
	importRecord, err := records.System("start CSV import").Create(ctx, importEntity, inputRecord)
	if err != nil {
		return dygo.ImportInfo{}, err
	}
	importID, ok := integer(importRecord["id"])
	if !ok {
		return dygo.ImportInfo{}, fmt.Errorf("import record id is invalid")
	}
	importName := stringValue(importRecord["name"])
	// One audited header owns the silent staging rows. Only the worker
	// creates business Records, under the submitting user's permissions.
	parent := jsonString(importName)
	err = db.StageSystemRows(ctx, tx, coreApp, rowEntity, len(rows), func(i int) db.RecordInput {
		return db.RecordInput{
			"import":     parent,
			"row-number": jsonInt(int64(i + 1)),
			"status":     jsonString("queued"),
			"data":       rows[i],
		}
	})
	if err != nil {
		return dygo.ImportInfo{}, err
	}
	payload := processPayload{ImportID: importID, ImportName: importName, Target: target, Actor: actor}
	jobs, err := dygodata.NewJobDataFromBeginner(tx)
	if err != nil {
		return dygo.ImportInfo{}, err
	}
	if _, err := processJob.Enqueue(ctx, jobs, payload, dygo.EnqueueOptions{IdempotencyKey: "import:" + importName}); err != nil {
		return dygo.ImportInfo{}, err
	}
	return importSummary(importRecord), nil
}

func (s service) Progress(ctx context.Context, id int64) (dygo.ImportInfo, error) {
	if id <= 0 {
		return dygo.ImportInfo{}, dygo.ActionError{Code: "invalid_request", Message: "import id must be positive"}
	}
	records := dygodata.NewRecordData(s.conn, nil).AsSystem("read CSV import")
	record, err := records.Get(ctx, coreApp, importEntity, id)
	if err != nil {
		return dygo.ImportInfo{}, err
	}
	if !s.actor.Administrator && stringValue(record["actor"]) != strings.TrimSpace(s.actor.Email) {
		return dygo.ImportInfo{}, dygo.ActionError{Code: "permission_denied", Message: "permission denied"}
	}
	return importSummary(record), nil
}

func (s service) Status(ctx context.Context, id int64) (dygo.ImportInfo, error) {
	info, err := s.Progress(ctx, id)
	if err != nil {
		return dygo.ImportInfo{}, err
	}
	records := dygodata.NewRecordData(s.conn, nil).AsSystem("read CSV import")
	const limit = 2500
	var after int64
	for {
		rows, err := records.List(ctx, coreApp, rowEntity, importRowsAfter(info.Name, after, limit))
		if err != nil {
			return dygo.ImportInfo{}, err
		}
		for _, row := range rows.Records {
			after = number(row["row-number"])
			info.Rows = append(info.Rows, dygo.ImportRowInfo{
				RowNumber: int(after), Status: stringValue(row["status"]),
				Error: stringValue(row["error"]), RecordID: number(row["record-id"]),
			})
		}
		if len(rows.Records) < limit {
			return info, nil
		}
	}
}

func importRowsAfter(name string, after int64, limit int) dygo.RecordListParams {
	return dygo.RecordListParams{
		Limit: limit, Sort: []dygo.RecordSort{{Field: "row-number"}},
		Filters: []dygo.RecordFilter{
			{Field: "import", Operator: "eq", Value: name},
			{Field: "row-number", Operator: "gt", Value: strconv.FormatInt(after, 10)},
		},
	}
}

func importSummary(record dygo.Record) dygo.ImportInfo {
	return dygo.ImportInfo{
		CreatedAt: stringValue(record["created-at"]),
		ID:        number(record["id"]),
		Name:      stringValue(record["name"]),
		Target:    dygo.ImportTarget{App: stringValue(record["app"]), Entity: stringValue(record["entity"])},
		Status:    stringValue(record["status"]),
		Error:     stringValue(record["error"]),
		TotalRows: int(number(record["total-rows"])),
		Processed: int(number(record["processed-rows"])),
		Succeeded: int(number(record["succeeded-rows"])),
		Failed:    int(number(record["failed-rows"])),
	}
}

type processPayload struct {
	ImportID   int64             `json:"import-id"`
	ImportName string            `json:"import-name"`
	Target     dygo.ImportTarget `json:"target"`
	Actor      dygo.Actor        `json:"actor"`
}

var processJob = dygo.NewTypedJob[processPayload](coreApp, "process-import")

// RegisterJob registers the durable import processor used by dygo workers.
func RegisterJob(registry dygo.JobRegistry) error {
	return processJob.Register(registry, process)
}

func jsonString(value string) json.RawMessage { data, _ := json.Marshal(value); return data }
func jsonInt(value int64) json.RawMessage     { data, _ := json.Marshal(value); return data }
func stringValue(value any) string            { valueString, _ := value.(string); return valueString }
func integer(value any) (int64, bool) {
	switch number := value.(type) {
	case int64:
		return number, true
	case int32:
		return int64(number), true
	case int:
		return int64(number), true
	case float64:
		return int64(number), true
	default:
		return 0, false
	}
}

func number(value any) int64 { number, _ := integer(value); return number }
