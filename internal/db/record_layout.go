package db

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/hapyco/dygo/internal/entity/fieldtype"
	"github.com/hapyco/dygo/internal/entity/schema"
)

type layoutKey struct {
	app, entity string
	slug        string
}

// WithReadMetadata reuses the Entity already resolved for a single read
// request. Writes resolve their own layout inside the mutation transaction.
func (s RecordStore) WithReadMetadata(ctx context.Context, meta MetadataEntityMeta) (RecordStore, error) {
	layout, err := privateRecordLayout(ctx, meta)
	if err != nil {
		return RecordStore{}, err
	}
	if !layout.IsPrivate {
		s.resolvedLayout = &layout
	}
	return s, nil
}

func (s RecordStore) recordLayout(ctx context.Context, slug string) (recordLayout, error) {
	if layout := s.resolvedLayout; layout != nil && layout.Slug == slug {
		return *layout, nil
	}
	return s.loadLayout(ctx, layoutKey{slug: slug})
}

func (s RecordStore) recordLayoutByIdentity(ctx context.Context, app, entity string) (recordLayout, error) {
	if layout := s.resolvedLayout; layout != nil && layout.AppName == app && layout.Entity == entity {
		return *layout, nil
	}
	return s.loadLayout(ctx, layoutKey{app: app, entity: entity})
}

func (s RecordStore) loadLayout(ctx context.Context, key layoutKey) (recordLayout, error) {
	tx, _ := s.queryer.(*recordTx)
	// Installing Apps are visible only to the lifecycle operation that requested them.
	if names, _ := ctx.Value(installingAppsKey{}).([]string); len(names) > 0 {
		tx = nil
	}
	if tx != nil {
		if layout, ok := tx.layouts[key]; ok {
			return layout, nil
		}
	}
	reader := NewMetadataReader(s.queryer).ForRecords()
	var meta MetadataEntityMeta
	var err error
	if key.slug != "" {
		meta, err = reader.GetEntityMeta(ctx, key.slug)
	} else {
		meta, err = reader.GetEntityMetaByIdentity(ctx, key.app, key.entity)
	}
	if err != nil {
		identity := key.slug
		if identity == "" {
			identity = recordIdentityName(key.app, key.entity)
		}
		if IsMetadataNotFound(err) {
			details := map[string]any{"entity": key.slug}
			if key.slug == "" {
				details = map[string]any{"app": key.app, "entity": key.entity}
			}
			return recordLayout{}, recordError(RecordErrorNotFound, "entity not found", details, err)
		}
		var classified RecordError
		if errors.As(classifyRecordDBError(err, identity), &classified) && classified.Code == RecordErrorSchemaNotReady {
			return recordLayout{}, classified
		}
		return recordLayout{}, recordError(RecordErrorInternal, "load entity metadata failed", map[string]any{"entity": identity}, err)
	}
	layout, err := privateRecordLayout(ctx, meta)
	if err == nil && tx != nil && !layout.IsPrivate {
		tx.layouts[key] = layout
	}
	return layout, err
}

type recordLayout struct {
	projection        recordProjection
	collectionNames   []string
	EntityID          int64
	AppName           string
	Entity            string
	Slug              string
	Label             string
	IsSingle          bool
	IsSystem          bool
	IsCollection      bool
	IsPrivate         bool
	PrivateOwnerField string
	Table             string
	Naming            schema.Naming
	Tree              *schema.Tree
	Fields            []recordField
	FieldByName       map[string]recordField
	Collections       map[string]recordCollection
}

type recordProjection struct {
	entity     string
	selectSQL  string
	columns    []recordColumn
	readFields []string
}

type recordColumn struct {
	name      string
	fieldType string
	valueKind string
}

type recordField struct {
	ID         int64
	Name       string
	Type       string
	Required   bool
	Default    json.RawMessage
	Fetch      recordFieldFetch
	Options    recordFieldOptions
	Column     string
	Storage    bool
	WriteOnly  bool
	Listable   bool
	Nameable   bool
	ValueKind  string
	SystemName bool
}

func (f systemRecordField) recordField() recordField {
	return recordField{
		Name: f.Name, Type: f.Type, Column: f.Column, Required: f.Required,
		Storage: true, Listable: f.Listable, Nameable: f.Nameable,
		ValueKind: f.ValueKind, SystemName: f.Name == systemFieldName,
	}
}

// Generated names can be matched and fetched even when the Entity has no
// editable name Field.
func (l recordLayout) fieldOrName(name string) (recordField, bool) {
	if name == systemFieldName {
		field, ok := systemRecordFieldByName(name)
		return field.recordField(), ok
	}
	field, ok := l.FieldByName[name]
	return field, ok
}

type recordFieldOptions struct {
	App          string                 `json:"app,omitempty"`
	Values       []string               `json:"values,omitempty"`
	Entity       string                 `json:"entity,omitempty"`
	DisplayField string                 `json:"display-field,omitempty"`
	Filters      []fieldtype.LinkFilter `json:"filters,omitempty"`
	ForeignKey   *bool                  `json:"foreign-key,omitempty"`
}

type recordFieldFetch struct {
	From string `json:"from,omitempty"`
}

type recordCollection struct {
	Field          recordField
	ParentEntityID int64
	Layout         *recordLayout
}

type recordCollectionRowInput struct {
	ID      int64
	Ordinal int64
	Input   RecordInput
}

func newRecordLayout(meta MetadataEntityMeta) (recordLayout, error) {
	var naming schema.Naming
	var err error
	if meta.IsCollection {
		naming = schema.CollectionRowNaming()
	} else {
		naming, err = parseRecordNaming(meta.Naming)
	}
	routeSlug := meta.RouteSlug()
	if routeSlug == "" {
		routeSlug = meta.Key
	}
	if err != nil {
		return recordLayout{}, recordError(RecordErrorInternal, "entity naming metadata is invalid", map[string]any{"entity": routeSlug}, err)
	}
	layout := recordLayout{
		EntityID:          meta.ID,
		AppName:           meta.App.Name,
		Entity:            meta.Key,
		Slug:              routeSlug,
		Label:             meta.Label,
		IsSingle:          meta.IsSingle,
		IsSystem:          meta.IsSystem,
		IsCollection:      meta.IsCollection,
		IsPrivate:         meta.IsPrivate,
		PrivateOwnerField: meta.PrivateOwnerField,
		Table:             entityTableName(meta.App.Name, meta.Key),
		Naming:            naming,
		Tree:              meta.Tree,
		FieldByName:       map[string]recordField{},
		Collections:       map[string]recordCollection{},
	}
	if naming.Strategy == schema.NamingStrategyManual {
		nameField, ok := systemRecordFieldByName(systemFieldName)
		if !ok {
			return recordLayout{}, recordError(RecordErrorInternal, "system name field metadata is missing", map[string]any{"entity": routeSlug}, nil)
		}
		field := nameField.recordField()
		layout.Fields = append(layout.Fields, field)
		layout.FieldByName[field.Name] = field
	}
	for _, metadataField := range meta.Fields {
		definition, ok := fieldtype.DefaultDefinition(metadataField.Type)
		if !ok {
			return recordLayout{}, recordError(RecordErrorInternal, "field type metadata is invalid", map[string]any{"entity": routeSlug, "field": metadataField.Name, "type": metadataField.Type}, nil)
		}
		field := recordField{
			ID:        metadataField.ID,
			Name:      metadataField.Name,
			Type:      metadataField.Type,
			Required:  metadataField.Required,
			Default:   metadataField.Default,
			Storage:   definition.Behavior.Stored,
			WriteOnly: definition.Behavior.WriteOnly,
			Listable:  definition.Behavior.Listable,
			Nameable:  definition.Behavior.NameRenderable,
			ValueKind: definition.Behavior.ValueKind,
		}
		if len(metadataField.Options) > 0 {
			if err := json.Unmarshal(metadataField.Options, &field.Options); err != nil {
				return recordLayout{}, recordError(RecordErrorInternal, "field options metadata is invalid", map[string]any{"entity": routeSlug, "field": metadataField.Name}, err)
			}
		}
		if len(metadataField.Fetch) > 0 {
			if err := json.Unmarshal(metadataField.Fetch, &field.Fetch); err != nil {
				return recordLayout{}, recordError(RecordErrorInternal, "field fetch metadata is invalid", map[string]any{"entity": routeSlug, "field": metadataField.Name}, err)
			}
		}
		if field.Storage {
			field.Column = recordColumnForField(field.Name, field.Type)
		}
		layout.Fields = append(layout.Fields, field)
		layout.FieldByName[field.Name] = field
	}
	for fieldName, childMeta := range meta.Collections {
		field, ok := layout.FieldByName[fieldName]
		if !ok || field.Type != "collection" {
			return recordLayout{}, recordError(RecordErrorInternal, "collection metadata does not match parent field", map[string]any{"entity": routeSlug, "field": fieldName}, nil)
		}
		childLayout, err := newRecordLayout(childMeta)
		if err != nil {
			return recordLayout{}, err
		}
		if field.ID <= 0 {
			return recordLayout{}, recordError(RecordErrorInternal, "collection field metadata id is missing", map[string]any{"entity": routeSlug, "field": fieldName}, nil)
		}
		layout.Collections[fieldName] = recordCollection{Field: field, ParentEntityID: layout.EntityID, Layout: &childLayout}
	}
	// Compile the SQL projection and its decoder together. Every row uses
	// the same order, including Link display names and hidden write-only fields.
	columns := make([]string, 0, len(systemRecordFields)+len(layout.Fields))
	projection := recordProjection{entity: layout.Entity, columns: make([]recordColumn, 0, cap(columns))}
	for _, field := range systemRecordFields {
		if field.Selected {
			columns = append(columns, recordSourceColumn(field.Column))
			projection.columns = append(projection.columns, recordColumn{field.Name, field.Type, field.ValueKind})
		}
	}
	for _, field := range layout.Fields {
		if _, ok := layout.Collections[field.Name]; ok {
			layout.collectionNames = append(layout.collectionNames, field.Name)
		}
		if field.Storage && !field.WriteOnly && !field.SystemName {
			columns = append(columns, linkValueCodec{}.displaySQL(layout, field))
			projection.columns = append(projection.columns, recordColumn{field.Name, field.Type, field.ValueKind})
		}
	}
	projection.selectSQL = strings.Join(columns, ", ")
	layout.projection = projection
	return layout, nil
}

func recordSourceColumn(column string) string {
	return quoteIdent(recordSelectSourceAlias) + "." + quoteIdent(column)
}

func (p recordProjection) recordFromValues(values []any) (Record, error) {
	expected := len(p.columns) + len(p.readFields)
	if len(values) != expected {
		return nil, recordError(RecordErrorInternal, "record column count did not match metadata", map[string]any{"entity": p.entity, "expected": expected, "actual": len(values)}, nil)
	}
	record := make(Record, len(p.columns))
	for i, column := range p.columns {
		record[column.name] = column.decode(values[i])
	}
	for i, field := range p.readFields {
		allowed, ok := values[len(p.columns)+i].(bool)
		if !ok {
			return nil, recordError(RecordErrorInternal, "record access value was invalid", map[string]any{"entity": p.entity, "field": field}, nil)
		}
		if !allowed {
			delete(record, field)
		}
	}
	return record, nil
}
