package imports_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hapyco/dygo/internal/actions"
	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/imports"
	"github.com/hapyco/dygo/internal/permissions"
	"github.com/hapyco/dygo/internal/testdb"
	"github.com/hapyco/dygo/pkg/dygo"
)

func TestPostgresImportSubmission(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Open(t)
	if _, err := db.SyncMetadataSchema(ctx, pool, filepath.Join("..", "..")); err != nil {
		t.Fatal(err)
	}
	newActor := func(email string) dygo.Actor {
		actor := dygo.Actor{Email: email, Administrator: true}
		if err := pool.QueryRow(ctx, `INSERT INTO "user" (name,email,full_name,administrator) VALUES ($1,$1,'Admin',true) RETURNING id`, email).Scan(&actor.UserID); err != nil {
			t.Fatal(err)
		}
		return actor
	}
	actor := newActor("manager@example.test")
	target := dygo.ImportTarget{App: "core", Entity: "role"}
	const csv = "name,label\nsales,Sales\n"
	const equivalent = "label,name\r\n\"Sales\",sales\r\n"
	options := dygo.ImportOptions{IdempotencyKey: "submit"}
	service := imports.NewService(pool, actor)

	// A Business App can stage an import, inspect it, then roll back both
	// the request and Job by returning an action error.
	registry := &actions.Registry{}
	rollback := errors.New("cancel action")
	err := registry.RegisterEntity("core", "role", dygo.EntityActionDefinition{Name: "load", Label: "Load", Selection: dygo.ActionSelectionCollection}, func(ctx context.Context, call dygo.EntityActionCall) (any, error) {
		info, err := call.Imports.Start(ctx, target, strings.NewReader(csv), options)
		if err != nil {
			return nil, err
		}
		status, err := call.Imports.Status(ctx, info.ID)
		if err != nil {
			return nil, err
		}
		if len(status.Rows) != 1 {
			t.Errorf("staged import = %+v", status)
		}
		return nil, rollback
	})
	if err != nil {
		t.Fatal(err)
	}
	executor := actions.Executor{DB: pool, Registry: registry, Authorizer: permissions.NewChecker(pool)}
	if _, err := executor.Execute(ctx, "role", "load", actor, nil, nil); !errors.Is(err, rollback) {
		t.Fatalf("rollback action: %v", err)
	}

	// Same-key requests converge on one ID. Two tabs confirming the same
	// prior Import with different keys can also create only one new Job.
	race := func(first, second dygo.ImportOptions) dygo.ImportInfo {
		t.Helper()
		type result struct {
			info dygo.ImportInfo
			err  error
		}
		ch := make(chan result, 2)
		for _, opts := range []dygo.ImportOptions{first, second} {
			go func() {
				info, err := service.Start(ctx, target, strings.NewReader(csv), opts)
				ch <- result{info, err}
			}()
		}
		a, b := <-ch, <-ch
		if a.err != nil || b.err != nil {
			t.Fatalf("race: %v, %v", a.err, b.err)
		}
		if a.info.Duplicate || a.info.Replayed {
			a, b = b, a
		}
		if a.info.ID == 0 || a.info.CreatedAt == "" || a.info.Duplicate || a.info.Replayed || b.info.ID != a.info.ID || b.info.Replayed != (first == second) || b.info.Duplicate != (first != second) {
			t.Fatalf("concurrent submissions: %+v, %+v", a.info, b.info)
		}
		return a.info
	}
	first := race(options, options)
	duplicate, err := service.Start(ctx, target, strings.NewReader(equivalent), dygo.ImportOptions{})
	if err != nil || !duplicate.Duplicate || duplicate.ID != first.ID {
		t.Fatalf("mapped duplicate: %+v, %v", duplicate, err)
	}
	second := race(dygo.ImportOptions{IdempotencyKey: "tab-1", PreviousImportID: first.ID}, dygo.ImportOptions{IdempotencyKey: "tab-2", PreviousImportID: first.ID})
	if second.ID == first.ID {
		t.Fatal("confirmed import reused the previous ID")
	}
	retry, err := service.Start(ctx, target, strings.NewReader(equivalent), options)
	if err != nil || !retry.Replayed || retry.ID != first.ID {
		t.Fatalf("late retry: %+v, %v", retry, err)
	}
	_, err = service.Start(ctx, target, strings.NewReader("name,label\nother,Other\n"), options)
	var conflict dygo.ActionError
	if !errors.As(err, &conflict) || conflict.Code != "conflict" {
		t.Fatalf("changed content: %v", err)
	}
	var requests, rows, jobs int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM "import"), (SELECT count(*) FROM import_row), (SELECT count(*) FROM job_execution WHERE idempotency_key LIKE 'import:%')`).Scan(&requests, &rows, &jobs); err != nil || requests != 2 || rows != 2 || jobs != 2 {
		t.Fatalf("imports=%d rows=%d jobs=%d err=%v", requests, rows, jobs, err)
	}
	other := imports.NewService(pool, newActor("another@example.test"))
	separate, err := other.Start(ctx, target, strings.NewReader(csv), options)
	if err != nil || separate.ID == first.ID || separate.Duplicate || separate.Replayed {
		t.Fatalf("different user: %+v, %v", separate, err)
	}
}
