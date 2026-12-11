package files

import (
	"bytes"
	"context"
	"maps"
	"strconv"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/dygodata"
	jobstore "github.com/hapyco/dygo/internal/jobs/store"
	"github.com/hapyco/dygo/pkg/dygo"
)

// ValidateCreateInput prevents a client from assigning an existing File to a
// new Record by passing its ID instead of uploading the file.
func ValidateCreateInput(meta db.MetadataEntityMeta, input dygo.RecordInput) error {
	for _, field := range meta.Fields {
		if field.Type != "attachment" {
			continue
		}
		if raw, ok := input[field.Name]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return db.RecordError{Code: db.RecordErrorValidation, Message: "upload a new file for this field", Details: map[string]any{"field": field.Name}}
		}
	}
	return nil
}

// CreateWithAttachments uses the same actor-scoped Record creation as a Business
// App. Only Files created by this transaction can receive the new Record ID.
func (s Service) CreateWithAttachments(ctx context.Context, app, entity string, input dygo.RecordInput, uploads map[string]dygo.FileUpload) (dygo.Record, error) {
	if err := s.require(); err != nil {
		return nil, err
	}
	if s.actor == nil || s.actor.UserID <= 0 {
		return nil, fileError("permission_denied", "attachment creation requires an actor")
	}
	if len(uploads) == 0 {
		return nil, fileError("invalid_request", "an attachment is required")
	}
	beginner, ok := s.queryer.(jobstore.Beginner)
	if !ok {
		return nil, fileError("service_unavailable", "attachment transaction is unavailable")
	}
	ctx = s.actorContext(ctx)
	tx, err := beginner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	bound, err := s.bindQueryer(tx)
	if err != nil {
		return nil, err
	}
	var keys []string
	bound.rollbackKeys = &keys
	keep := false
	defer func() {
		if !keep {
			bound.Rollback(context.WithoutCancel(ctx))
		}
	}()
	record, err := bound.createWithAttachments(ctx, app, entity, input, uploads)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		keep = !db.CommitRolledBack(err)
		return nil, err
	}
	keep = true
	if s.rollbackKeys != nil {
		// An enclosing Entity action still owns the outer transaction.
		*s.rollbackKeys = append(*s.rollbackKeys, keys...)
	}
	return record, nil
}

func (s Service) createWithAttachments(ctx context.Context, app, entity string, input dygo.RecordInput, uploads map[string]dygo.FileUpload) (dygo.Record, error) {
	meta, err := db.NewMetadataReader(s.queryer).GetEntityMetaByIdentity(ctx, app, entity)
	if err != nil {
		return nil, err
	}
	if err := ValidateCreateInput(meta, input); err != nil {
		return nil, err
	}
	fields := db.MetadataFieldsByName(meta)
	values := make(dygo.RecordInput, len(input)+len(uploads))
	maps.Copy(values, input)
	ids := make(map[string]int64, len(uploads))
	for name, upload := range uploads {
		if fields[name].Type != "attachment" || targetProvided(upload.Target) || input[name] != nil {
			return nil, fileError("invalid_request", "each file must supply one attachment field")
		}
		file, err := s.Upload(ctx, upload)
		if err != nil {
			return nil, err
		}
		ids[name] = file.ID
		values[name] = jsonString(strconv.FormatInt(file.ID, 10))
	}

	records := dygodata.NewRecordData(s.queryer, s.hooks).AsActor(*s.actor)
	record, err := records.Create(ctx, app, entity, values)
	if err != nil {
		return nil, err
	}
	for name, id := range ids {
		if record[name] != strconv.FormatInt(id, 10) {
			return nil, fileError("conflict", "the Record did not retain its attachment")
		}
		// Create already checked the proposed row and Field. Requiring update
		// here would exclude users allowed only to submit new Records.
		target := dygo.FileTarget{App: app, Entity: entity, RecordID: record["id"].(int64), Field: name}
		file, err := s.bindTarget(ctx, id, target)
		if err != nil {
			return nil, err
		}
		if err := s.recordAttachment(ctx, file); err != nil {
			return nil, err
		}
	}
	return record, nil
}
