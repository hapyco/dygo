package imports

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/hapyco/dygo/pkg/dygo"
)

// Bound transaction time and make progress visible between batches.
const batchSize = 50

func process(ctx context.Context, job dygo.JobExecution, payload processPayload) error {
	if payload.ImportID <= 0 || payload.ImportName == "" || payload.Target.App == "" || payload.Target.Entity == "" {
		return fmt.Errorf("import job payload is invalid")
	}
	for {
		var done bool
		err := job.Records.Transaction(ctx, func(ctx context.Context, tx dygo.RecordData) error {
			header, err := payload.lock(ctx, tx)
			if err != nil {
				return err
			}
			done, err = payload.processBatch(ctx, tx, header)
			return err
		})
		if err != nil {
			if job.Attempt < job.MaxAttempts {
				return err
			}
			return errors.Join(err, payload.markInterrupted(ctx, job.Records))
		}
		if done {
			return nil
		}
	}
}

// The execution deadline may have passed. Preserve the last committed
// checkpoint so a manual retry can resume this Import.
func (p processPayload) markInterrupted(ctx context.Context, records dygo.RecordData) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return records.Transaction(ctx, func(ctx context.Context, tx dygo.RecordData) error {
		header, err := p.lock(ctx, tx)
		if err != nil || header["status"] == "succeeded" || header["status"] == "failed" {
			return err
		}
		_, err = tx.System("stop CSV import").Update(ctx, importEntity, p.ImportID, dygo.RecordInput{
			"status": jsonString("failed"), "error": jsonString("Import stopped. Retry the failed Job to resume."),
		})
		return err
	})
}

// All processors for this Import serialize on its header. Use the committed
// progress under the lock, never a snapshot read before a competing worker.
func (p processPayload) lock(ctx context.Context, tx dygo.RecordData) (dygo.Record, error) {
	page, err := tx.Lock(ctx, coreApp, importEntity, dygo.RecordListParams{
		Limit: 1, Filters: []dygo.RecordFilter{{Field: "id", Operator: "eq", Value: strconv.FormatInt(p.ImportID, 10)}},
	})
	if err != nil {
		return nil, err
	}
	if len(page.Records) == 0 {
		return nil, fmt.Errorf("import was not found")
	}
	header := page.Records[0]
	if header["name"] != p.ImportName || header["app"] != p.Target.App || header["entity"] != p.Target.Entity {
		return nil, fmt.Errorf("import job does not match its target")
	}
	return header, nil
}

func (p processPayload) processBatch(ctx context.Context, tx dygo.RecordData, header dygo.Record) (bool, error) {
	total, processed := number(header["total-rows"]), number(header["processed-rows"])
	if header["status"] == "succeeded" || header["status"] == "failed" && processed == total {
		return true, nil
	}
	user, err := tx.Get(ctx, coreApp, "user", p.Actor.UserID)
	if err != nil && !dygo.IsRecordError(err, dygo.RecordErrorNotFound) {
		return false, err
	}
	if user != nil && header["actor"] != user["name"] {
		return false, fmt.Errorf("import job does not match its actor")
	}
	p.Actor.Email = stringValue(user["email"])
	p.Actor.Administrator = user["administrator"] == true
	rows, err := tx.List(ctx, coreApp, rowEntity, dygo.RecordListParams{
		Limit: batchSize, Sort: []dygo.RecordSort{{Field: "row-number"}},
		Filters: []dygo.RecordFilter{
			{Field: "import", Operator: "eq", Value: p.ImportName},
			{Field: "row-number", Operator: "gt", Value: strconv.FormatInt(processed, 10)},
		},
	})
	if err != nil {
		return false, err
	}
	if len(rows.Records) == 0 && processed < total {
		return false, fmt.Errorf("import rows are missing")
	}
	// Only Core bookkeeping gets system access. Each ordinary Create runs
	// with current permissions in a savepoint inside this same transaction.
	writer := tx.System("process import " + p.ImportName)
	actor := tx.AsActor(p.Actor)
	failed := number(header["failed-rows"])
	for _, row := range rows.Records {
		processed++
		if number(row["row-number"]) != processed {
			return false, fmt.Errorf("import rows are out of sequence")
		}
		// Older processors could commit row outcomes before header totals.
		switch row["status"] {
		case "failed":
			failed++
			continue
		case "succeeded":
			continue
		}
		outcome, err := p.createRow(ctx, actor, row, user["enabled"] == true)
		if err != nil {
			return false, err
		}
		if _, err := writer.Update(ctx, rowEntity, number(row["id"]), outcome); err != nil {
			return false, err
		}
		if outcome["error"] != nil {
			failed++
		}
	}
	status := "running"
	if processed == total {
		status = "succeeded"
		if failed > 0 {
			status = "failed"
		}
	}
	_, err = writer.Update(ctx, importEntity, p.ImportID, dygo.RecordInput{
		"status": jsonString(status), "processed-rows": jsonInt(processed), "succeeded-rows": jsonInt(processed - failed),
		"failed-rows": jsonInt(failed), "error": []byte("null"),
	})
	return processed == total, err
}

func (p processPayload) createRow(ctx context.Context, actor dygo.RecordData, row dygo.Record, enabled bool) (dygo.RecordInput, error) {
	if !enabled {
		return dygo.RecordInput{"status": jsonString("failed"), "error": jsonString("import actor is disabled or missing")}, nil
	}
	values, ok := row["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid stored CSV row")
	}
	input := make(dygo.RecordInput, len(values))
	for field, value := range values {
		input[field] = jsonString(stringValue(value))
	}
	created, err := actor.Create(ctx, p.Target.App, p.Target.Entity, input)
	if err == nil {
		return dygo.RecordInput{"status": jsonString("succeeded"), "record-id": jsonInt(created["id"].(int64))}, nil
	}
	var failure dygo.RecordError
	if errors.As(err, &failure) {
		switch failure.Code {
		case dygo.RecordErrorInvalidRequest, dygo.RecordErrorValidation, dygo.RecordErrorPermissionDenied, dygo.RecordErrorNotFound, dygo.RecordErrorConstraintViolation:
			return dygo.RecordInput{"status": jsonString("failed"), "error": jsonString(failure.Message)}, nil
		}
	}
	// An infrastructure failure must retry the batch, not reject the CSV row.
	return nil, err
}
