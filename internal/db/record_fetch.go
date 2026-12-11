package db

import (
	"context"
	"encoding/json"
	"strings"
)

// WithFetchReadScopeResolver binds linked Record reads to the caller's access mode.
func (s RecordStore) WithFetchReadScopeResolver(resolve func(context.Context, RecordQueryer, string, string) (RecordScope, error)) RecordStore {
	s.fetchReadScopeResolver = resolve
	return s
}

type fetchKey struct {
	table, field, value string
}

type fetchedLink struct {
	layout recordLayout
	record Record
}

func (s RecordStore) applyFetchedFields(ctx context.Context, layout recordLayout, input RecordInput, base Record) error {
	// Reuse only authorized reads within this input. Hooks, other Records and
	// later mutations must see fresh permissions and linked values.
	links := make(map[fetchKey]fetchedLink)
	for _, field := range layout.Fields {
		if strings.TrimSpace(field.Fetch.From) == "" {
			continue
		}
		if !field.Storage || field.WriteOnly || field.Type == "collection" {
			continue
		}
		value, err := s.resolveFetchedField(ctx, layout, input, base, field, links)
		if err != nil {
			return err
		}
		input[field.Name] = value
	}
	return nil
}

func (s RecordStore) resolveFetchedField(ctx context.Context, layout recordLayout, input RecordInput, base Record, destination recordField, links map[fetchKey]fetchedLink) (json.RawMessage, error) {
	segments := strings.Split(strings.TrimSpace(destination.Fetch.From), ".")
	if len(segments) < 2 {
		return json.RawMessage("null"), recordError(RecordErrorInternal, "field fetch metadata is invalid", map[string]any{"entity": layout.Entity, "field": destination.Name}, nil)
	}

	currentLayout := layout
	var currentRecord Record
	for index, segment := range segments {
		field, ok := currentLayout.fieldOrName(segment)
		if !ok {
			return json.RawMessage("null"), recordError(RecordErrorInternal, "field fetch path is invalid", map[string]any{"entity": layout.Entity, "field": destination.Name, "segment": segment}, nil)
		}

		var raw json.RawMessage
		if index == 0 {
			raw = fetchInputValue(field, input, base)
		} else {
			if _, ok := currentRecord[field.Name]; !ok {
				return nil, recordError(RecordErrorPermissionDenied, "fetched field is not readable", map[string]any{"entity": currentLayout.Entity, "field": field.Name}, nil)
			}
			raw = fetchRecordValue(currentRecord, field)
		}

		if rawIsNull(raw) {
			return json.RawMessage("null"), nil
		}
		if index == len(segments)-1 {
			return raw, nil
		}
		if field.Type != "link" {
			return json.RawMessage("null"), recordError(RecordErrorInternal, "field fetch path segment is not a link", map[string]any{"entity": currentLayout.Entity, "field": field.Name}, nil)
		}
		key := fetchKey{currentLayout.Table, field.Name, string(raw)}
		link, ok := links[key]
		if !ok {
			var err error
			link, err = s.readFetchedLink(ctx, currentLayout, field, raw)
			if err != nil {
				return nil, err
			}
			links[key] = link
		}
		currentLayout, currentRecord = link.layout, link.record
	}
	return json.RawMessage("null"), nil
}

// Each hop needs its own policy. The source predicate can reference columns
// that do not exist on the linked Entity.
func (s RecordStore) fetchTargetStore(ctx context.Context, target recordLayout) (RecordStore, error) {
	if target.IsPrivate {
		return s.withPrivateOwnerScope(ctx, target)
	}
	if s.fetchReadScopeResolver == nil {
		if s.requireFetchReadScope {
			return RecordStore{}, recordError(RecordErrorPermissionDenied, "fetched Record access is unavailable", nil, nil)
		}
		return s, nil
	}
	scope, err := s.fetchReadScopeResolver(ctx, s.queryer, target.AppName, target.Entity)
	if err != nil {
		return RecordStore{}, err
	}
	return s.WithScope(scope), nil
}

func fetchInputValue(field recordField, input RecordInput, base Record) json.RawMessage {
	if raw, ok := input[field.Name]; ok {
		return cloneRawMessage(raw)
	}
	return fetchRecordValue(base, field)
}

func fetchRecordValue(record Record, field recordField) json.RawMessage {
	if record == nil {
		return json.RawMessage("null")
	}
	value, ok := record[field.Name]
	if !ok || value == nil {
		return json.RawMessage("null")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage("null")
	}
	return raw
}

func (s RecordStore) readFetchedLink(ctx context.Context, source recordLayout, field recordField, raw json.RawMessage) (fetchedLink, error) {
	codec := s.linkValueCodec()
	name, err := codec.nameFromRaw(ctx, source, field, raw)
	if err != nil {
		return fetchedLink{}, err
	}
	id, err := codec.idByName(ctx, source, field, name)
	if err != nil {
		return fetchedLink{}, err
	}
	target, err := s.fetchTargetLayout(ctx, source, field)
	if err != nil {
		return fetchedLink{}, err
	}
	read, err := s.fetchTargetStore(ctx, target)
	if err != nil {
		return fetchedLink{}, err
	}
	record, err := read.getRecordWithLayout(ctx, target, id)
	if err != nil {
		return fetchedLink{}, err
	}
	return fetchedLink{layout: target, record: record}, nil
}

func (s RecordStore) fetchTargetLayout(ctx context.Context, layout recordLayout, field recordField) (recordLayout, error) {
	targetApp := strings.TrimSpace(field.Options.App)
	if targetApp == "" {
		targetApp = layout.AppName
	}
	targetEntity := strings.TrimSpace(field.Options.Entity)
	if targetEntity == "" {
		return recordLayout{}, recordError(RecordErrorInternal, "link field target metadata is invalid", map[string]any{"entity": layout.Entity, "field": field.Name}, nil)
	}
	return s.recordLayoutByIdentity(ctx, targetApp, targetEntity)
}

func cloneRawMessage(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	cloned := make([]byte, len(raw))
	copy(cloned, raw)
	return cloned
}
