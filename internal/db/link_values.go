package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

type linkTarget struct{ table, name string }

type linkValueCodec struct {
	queryer      RecordQueryer
	stagingLinks map[linkTarget]int64
}

func (s RecordStore) linkValueCodec() linkValueCodec {
	return linkValueCodec{queryer: s.queryer, stagingLinks: s.stagingLinks}
}

func (c linkValueCodec) storageValue(ctx context.Context, layout recordLayout, field recordField, raw json.RawMessage) (any, error) {
	if field.Type == "secret" {
		return secretStorageValue(ctx, layout, field, raw)
	}
	if field.Type != "link" {
		return recordDBValue(field, raw)
	}
	if rawIsNull(raw) {
		return nil, nil
	}
	var name string
	if err := json.Unmarshal(raw, &name); err == nil {
		return c.idByName(ctx, layout, field, name)
	}
	return nil, linkNameRequiredError(layout, field)
}

func (c linkValueCodec) displaySQL(layout recordLayout, field recordField) string {
	if field.Type != "link" {
		return recordSourceColumn(field.Column)
	}
	targetTable, ok := linkTargetTable(layout, field)
	if !ok {
		return recordSourceColumn(field.Column)
	}
	return fmt.Sprintf("(SELECT %s FROM %s WHERE %s = %s) AS %s", quoteIdent("name"), quoteIdent(targetTable), quoteIdent("id"), recordSourceColumn(field.Column), quoteIdent(field.Column))
}

func (c linkValueCodec) nameFromRaw(ctx context.Context, layout recordLayout, field recordField, raw json.RawMessage) (string, error) {
	var name string
	if err := json.Unmarshal(raw, &name); err == nil {
		return name, nil
	}
	return "", linkNameRequiredError(layout, field)
}

func (c linkValueCodec) idByName(ctx context.Context, layout recordLayout, field recordField, name string) (int64, error) {
	targetTable, ok := linkTargetTable(layout, field)
	if !ok {
		return 0, recordError(RecordErrorInternal, "link field target metadata is invalid", map[string]any{"entity": layout.Entity, "field": field.Name}, nil)
	}
	key := linkTarget{targetTable, name}
	if id, ok := c.stagingLinks[key]; ok {
		return id, nil
	}
	var id int64
	err := c.queryer.QueryRow(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE %s = $1", quoteIdent("id"), quoteIdent(targetTable), quoteIdent("name")), name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, recordError(RecordErrorValidation, "link target not found", map[string]any{"entity": layout.Entity, "field": field.Name, "target": field.Options.Entity, "name": name}, err)
	}
	if err != nil {
		return 0, classifyRecordDBError(err, field.Options.Entity)
	}
	if c.stagingLinks != nil {
		c.stagingLinks[key] = id
	}
	return id, nil
}

func linkTargetTable(layout recordLayout, field recordField) (string, bool) {
	targetEntity := strings.TrimSpace(field.Options.Entity)
	if targetEntity == "" {
		return "", false
	}
	targetApp := strings.TrimSpace(field.Options.App)
	if targetApp == "" {
		targetApp = layout.AppName
	}
	return entityTableName(targetApp, targetEntity), true
}

func linkNameRequiredError(layout recordLayout, field recordField) error {
	return recordError(RecordErrorValidation, "link field must be a record name", map[string]any{"entity": layout.Entity, "field": field.Name, "target": field.Options.Entity}, nil)
}
