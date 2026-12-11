// Package actiongen scaffolds app-owned Entity actions.
package actiongen

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hapyco/dygo/internal/project"
	"github.com/hapyco/dygo/internal/runnergen"
	"github.com/hapyco/dygo/internal/shape"
)

// Result describes an Entity action scaffold and its runner wiring.
type Result struct {
	ActionFile, RunnerFile     string
	ActionStatus, RunnerStatus string
}

// Generate creates an action starter and updates the generated project runner.
func Generate(root, app, entity, name string, dryRun bool) (Result, error) {
	root = filepath.Clean(root)
	for _, value := range []struct{ kind, name string }{{"app", app}, {"entity", entity}, {"action", name}} {
		if err := shape.ValidateMetadataName(value.kind, value.name); err != nil {
			return Result{}, err
		}
	}
	metadata, err := project.LoadMetadata(root)
	if err != nil {
		return Result{}, err
	}
	owned := false
	for _, candidate := range metadata.Apps {
		if candidate.Manifest.Name == app && runnergen.IsProjectOwnedApp(root, candidate.Dir) {
			owned = true
		}
	}
	if !owned {
		return Result{}, fmt.Errorf("project-owned app %q not found under apps/", app)
	}
	entityDir := ""
	for _, candidate := range metadata.Entities {
		if candidate.AppName == app && candidate.Entity.Name == entity {
			if candidate.IsCollection() {
				return Result{}, fmt.Errorf("collection Entity %q cannot register actions", entity)
			}
			entityDir = filepath.Dir(candidate.Path)
		}
	}
	if entityDir == "" {
		return Result{}, fmt.Errorf("entity %q not found in app %q", entity, app)
	}
	actionFile := filepath.Join(entityDir, "actions", name, "action.go")
	exists, registered, err := runnergen.InspectFunctionFile(actionFile, "Register")
	if err != nil {
		return Result{}, err
	}
	if exists && !registered {
		return Result{}, fmt.Errorf("%s exists but does not expose Register(registry dygo.EntityActionRegistry) error", actionFile)
	}
	update, err := runnergen.Render(root, runnergen.RenderOptions{ActionTarget: runnergen.ActionTarget{AppName: app, EntityName: entity, ActionName: name}})
	if err != nil {
		return Result{}, err
	}
	actionStatus := "existing"
	if !exists {
		actionStatus = "created"
		if dryRun {
			actionStatus = "would create"
		}
	}
	runnerStatus, err := runnergen.GeneratedFileStatus(update.RunnerFile, update.Source, dryRun)
	if err != nil {
		return Result{}, err
	}
	result := Result{ActionFile: actionFile, RunnerFile: update.RunnerFile, ActionStatus: actionStatus, RunnerStatus: runnerStatus}
	if dryRun {
		return result, nil
	}
	if !exists {
		source, err := starter(app, entity, name)
		if err != nil {
			return Result{}, err
		}
		if err := os.MkdirAll(filepath.Dir(actionFile), 0o755); err != nil {
			return Result{}, err
		}
		file, err := os.OpenFile(actionFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return Result{}, err
		}
		_, writeErr := file.Write(source)
		if err := file.Close(); err != nil {
			return Result{}, err
		}
		if writeErr != nil {
			return Result{}, writeErr
		}
	}
	if err := os.MkdirAll(filepath.Dir(update.RunnerFile), 0o755); err != nil {
		return Result{}, err
	}
	if _, err := runnergen.WriteFileIfChanged(update.RunnerFile, update.Source); err != nil {
		return Result{}, err
	}
	return result, nil
}

func starter(app, entity, name string) ([]byte, error) {
	words := strings.Split(name, "-")
	for i, word := range words {
		words[i] = strings.ToUpper(word[:1]) + word[1:]
	}
	return runnergen.FormatGoSource([]byte(fmt.Sprintf(`package action

import (
	"context"

	"github.com/hapyco/dygo/pkg/dygo"
)

// Register makes this Entity action available to the project runner.
func Register(registry dygo.EntityActionRegistry) error {
	return registry.RegisterEntity(%q, %q, dygo.EntityActionDefinition{
		Name: %q, Label: %q, Selection: dygo.ActionSelectionRecord,
	}, Run)
}

// Run handles the action in the caller's transaction.
func Run(ctx context.Context, call dygo.EntityActionCall) (any, error) {
	// TODO: implement the business action.
	return nil, dygo.ActionError{Code: "not_implemented", Message: "action is not implemented"}
}
`, app, entity, name, strings.Join(words, " "))))
}
