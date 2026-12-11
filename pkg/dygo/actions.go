package dygo

import (
	"context"
	"encoding/json"
)

// ActionSelection describes how many Records an Entity action accepts.
type ActionSelection string

const (
	ActionSelectionRecord     ActionSelection = "record"
	ActionSelectionSelection  ActionSelection = "selection"
	ActionSelectionCollection ActionSelection = "collection"
)

// EntityActionDefinition describes one callable action owned by an Entity.
type EntityActionDefinition struct {
	Name      string              `json:"name"`
	Label     string              `json:"label"`
	Selection ActionSelection     `json:"selection"`
	Confirm   string              `json:"confirm,omitempty"`
	Danger    bool                `json:"danger,omitempty"`
	Inputs    []EntityActionInput `json:"inputs,omitempty"`
}

// EntityActionInput declares one Field accepted by an Entity action.
type EntityActionInput struct {
	Name      string                    `json:"name"`
	Label     string                    `json:"label"`
	Type      string                    `json:"type"`
	Required  bool                      `json:"required,omitempty"`
	Default   any                       `json:"default,omitempty"`
	Options   *EntityActionInputOptions `json:"options,omitempty"`
	ValueKind string                    `json:"value-kind,omitempty"`
	Studio    EntityActionInputStudio   `json:"studio"`
}

// EntityActionInputOptions describes select values or a Link target.
type EntityActionInputOptions struct {
	Values []string `json:"values,omitempty"`
	App    string   `json:"app,omitempty"`
	Entity string   `json:"entity,omitempty"`
}

// EntityActionInputStudio is populated by dygo from the Field type registry.
type EntityActionInputStudio struct {
	Editor  string `json:"editor"`
	Display string `json:"display"`
}

// EntityActionCall contains one authorized, transactional action invocation.
type EntityActionCall struct {
	Actor         Actor
	RecordIDs     []int64
	Input         json.RawMessage
	Records       RecordData
	Jobs          JobData
	Imports       ImportData
	Files         FileData
	Timeline      TimelineData
	Notifications NotificationData
}

// EntityActionFunc handles one Entity action invocation.
type EntityActionFunc func(context.Context, EntityActionCall) (any, error)

// EntityActionRegistry is the public app-facing Entity action registration API.
type EntityActionRegistry interface {
	RegisterEntity(appName string, entity string, definition EntityActionDefinition, fn EntityActionFunc) error
}

// EntityActionRegistrar registers compiled app Entity actions with dygo.
type EntityActionRegistrar func(EntityActionRegistry) error

// ActionError is a stable App error that can cross the HTTP boundary.
type ActionError struct {
	Code    string
	Message string
	Details map[string]any
}

func (e ActionError) Error() string { return e.Message }
