package actions

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/permissions"
	"github.com/hapyco/dygo/internal/testdb"
	"github.com/hapyco/dygo/pkg/dygo"
)

func TestPostgresActionInputsRespectLinkPermissions(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Open(t)
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, ".dygo/apps/core"), os.DirFS("../../apps/core")); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"config/queues.yml":     "queues: [{name: default, concurrency: 4}]",
		"apps/expenses/app.yml": "name: expenses\nlabel: Expenses\nversion: 0.1.0",
		"apps/expenses/entities/claim/claim.entity.yml": `label: Claim
name: {strategy: manual, label: Reference}
fields:
  - {name: note, label: Note, type: text}
`,
		"apps/expenses/entities/department/department.entity.yml": `label: Department
name: {strategy: manual, label: Reference}
fields:
  - name: responsible
    label: Owner
    type: link
    options: {app: core, entity: user}
`,
	} {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SyncMetadataSchema(ctx, pool, root); err != nil {
		t.Fatal(err)
	}
	var actorID int64
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (name,email,full_name) VALUES ('actor@example.com','actor@example.com','Actor') RETURNING id`).Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE app SET status='active' WHERE name IN ('core','expenses');
		INSERT INTO "user" (name,email,full_name) VALUES ('other@example.com','other@example.com','Other');
		INSERT INTO role(name,label) VALUES ('submit','Submit');
		INSERT INTO user_role(name,user_id,role_id)
			SELECT 'submit', u.id, r.id FROM "user" u, role r WHERE u.name='actor@example.com' AND r.name='submit';
		INSERT INTO permission(name,entity_id,role_id,read,"when")
			SELECT 'department-read', e.id, r.id, true, '{"match":"all","conditions":[{"field":"record.responsible","equals":"actor.user"}]}'
			FROM entity e, role r WHERE e.name='expenses.department' AND r.name='submit';
		INSERT INTO permission(name,entity_id,role_id,actions)
			SELECT 'claim-submit', e.id, r.id, '["submit"]'
			FROM entity e, role r WHERE e.name='expenses.claim' AND r.name='submit';
		INSERT INTO expenses_department(name,responsible_id)
			SELECT 'visible',id FROM "user" WHERE name='actor@example.com';
		INSERT INTO expenses_department(name,responsible_id)
			SELECT 'hidden',id FROM "user" WHERE name='other@example.com'`); err != nil {
		t.Fatal(err)
	}
	registry := &Registry{}
	definition := dygo.EntityActionDefinition{
		Name: "submit", Label: "Submit", Selection: dygo.ActionSelectionCollection,
		Inputs: []dygo.EntityActionInput{
			{Name: "department", Label: "Department", Type: "link", Required: true, Options: &dygo.EntityActionInputOptions{Entity: "department"}},
			{Name: "priority", Label: "Priority", Type: "select", Default: "normal", Options: &dygo.EntityActionInputOptions{Values: []string{"normal", "urgent"}}},
		},
	}
	called := 0
	if err := registry.RegisterEntity("expenses", "claim", definition, func(_ context.Context, call dygo.EntityActionCall) (any, error) {
		called++
		var input map[string]string
		if err := json.Unmarshal(call.Input, &input); err != nil {
			return nil, err
		}
		return input, nil
	}); err != nil {
		t.Fatal(err)
	}
	executor := Executor{DB: pool, Registry: registry, Authorizer: permissions.NewChecker(pool)}
	actor := dygo.Actor{UserID: actorID, Email: "actor@example.com"}
	for _, input := range []string{`{}`, `{"department":"hidden"}`, `{"department":"missing"}`} {
		_, err := executor.Execute(ctx, "claim", "submit", actor, nil, json.RawMessage(input))
		var actionErr dygo.ActionError
		if !errors.As(err, &actionErr) || actionErr.Code != "validation_error" || actionErr.Details["field"] != "department" {
			t.Fatalf("input %s got %v", input, err)
		}
	}
	if called != 0 {
		t.Fatal("handler ran with invalid input")
	}
	result, err := executor.Execute(ctx, "claim", "submit", actor, nil, json.RawMessage(`{"department":"visible"}`))
	if err != nil {
		t.Fatal(err)
	}
	if called != 1 || result.(map[string]string)["priority"] != "normal" {
		t.Fatalf("called = %d, result = %#v", called, result)
	}
}
