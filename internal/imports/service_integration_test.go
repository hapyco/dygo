package imports

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/dygodata"
	jobruntime "github.com/hapyco/dygo/internal/jobs/runtime"
	jobstore "github.com/hapyco/dygo/internal/jobs/store"
	"github.com/hapyco/dygo/internal/testdb"
	"github.com/hapyco/dygo/pkg/dygo"
)

func TestPostgresImportWorkerPersistsOutcomesWithCurrentActorPermissions(t *testing.T) {
	pool := testdb.Open(t)
	ctx := t.Context()
	if _, err := db.SyncMetadataSchema(ctx, pool, filepath.Join("..", "..")); err != nil {
		t.Fatal(err)
	}
	store := db.NewRecordStoreWithHookPolicy(pool, db.RecordMutationHooksNone)
	user, err := store.SystemWriter().InsertReturningByIdentity(ctx, "core", "user", db.RecordInput{
		"email":         json.RawMessage(`"import-test@example.com"`),
		"full-name":     json.RawMessage(`"Import Test"`),
		"enabled":       json.RawMessage(`true`),
		"administrator": json.RawMessage(`true`),
	}, db.SystemMutationBootstrap)
	if err != nil {
		t.Fatal(err)
	}
	actor := dygo.Actor{UserID: user["id"].(int64), Email: "import-test@example.com", Administrator: true}
	jobs, err := jobstore.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(pool, actor)
	registry, err := jobruntime.NewRegistry([]dygo.JobRegistrar{RegisterJob})
	if err != nil {
		t.Fatal(err)
	}
	worker := jobruntime.Worker{Store: jobs, Registry: registry, Queryer: pool}

	// The import header, rows, and its Activity must roll back together if the
	// processor cannot be queued.
	if _, err := pool.Exec(ctx, `UPDATE "job" SET enabled = false WHERE key = 'process-import' AND app_id = (SELECT id FROM app WHERE name = 'core')`); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Start(ctx, dygo.ImportTarget{App: "core", Entity: "role"}, strings.NewReader("name,label\n"+strings.Repeat("rollback,Rollback\n", 600)), dygo.ImportOptions{}); err == nil {
		t.Fatal("Start() succeeded when the import Job was disabled")
	}
	var headerCount, rowCount, activityCount int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM "import"),
		(SELECT count(*) FROM import_row),
		(SELECT count(*) FROM activity WHERE entity_id = (SELECT id FROM entity WHERE name = 'core.import'))`).Scan(&headerCount, &rowCount, &activityCount); err != nil {
		t.Fatal(err)
	}
	if headerCount != 0 || rowCount != 0 || activityCount != 0 {
		t.Fatalf("failed enqueue left headers=%d rows=%d activity=%d", headerCount, rowCount, activityCount)
	}
	if _, err := pool.Exec(ctx, `UPDATE "job" SET enabled = true WHERE key = 'process-import' AND app_id = (SELECT id FROM app WHERE name = 'core')`); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		revoke  bool
		disable bool
	}{
		{name: "allowed"},
		{name: "disabled-after-enqueue", disable: true},
		{name: "permissions-revoked-after-enqueue", revoke: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "import-test-" + tc.name
			info, err := service.Start(ctx, dygo.ImportTarget{App: "core", Entity: "role"}, strings.NewReader("name,label\n"+name+",Imported role\n"), dygo.ImportOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var activityActor, activityReason string
			if err := pool.QueryRow(ctx, `SELECT u.name, a.details->>'system-reason'
				FROM activity a JOIN "user" u ON u.id = a.actor_id
				WHERE a.record_id = $1 AND a.operation = 'create'
					AND a.entity_id = (SELECT id FROM entity WHERE name = 'core.import')`, info.ID).Scan(&activityActor, &activityReason); err != nil {
				t.Fatal(err)
			}
			if activityActor != actor.Email || activityReason != "start CSV import" {
				t.Fatalf("import Activity actor=%q reason=%q", activityActor, activityReason)
			}
			if tc.disable {
				if _, err := pool.Exec(ctx, `UPDATE "user" SET enabled=false WHERE id=$1`, actor.UserID); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if _, err := pool.Exec(ctx, `UPDATE "user" SET enabled=true WHERE id=$1`, actor.UserID); err != nil {
						t.Error(err)
					}
				})
			}
			if tc.revoke {
				if _, err := pool.Exec(ctx, `UPDATE "user" SET administrator = false WHERE id = $1`, actor.UserID); err != nil {
					t.Fatal(err)
				}
			}
			result, err := worker.Run(ctx, jobruntime.Options{Queues: []jobruntime.Queue{{Name: "default", Concurrency: 1}}, WorkerID: "import-test-worker", Once: true})
			if err != nil {
				t.Fatal(err)
			}
			if result.Claimed != 1 || result.Succeeded != 1 || result.Failed != 0 {
				t.Fatalf("worker result = %+v, want one completed processor", result)
			}
			status, err := service.Status(ctx, info.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantStatus, wantSucceeded, wantFailed := "succeeded", 1, 0
			if tc.revoke || tc.disable {
				wantStatus, wantSucceeded, wantFailed = "failed", 0, 1
			}
			if status.Status != wantStatus || status.TotalRows != 1 || status.Processed != 1 || status.Succeeded != wantSucceeded || status.Failed != wantFailed || len(status.Rows) != 1 {
				t.Fatalf("import outcome = %+v", status)
			}
			progress, err := dygo.ImportProgress(ctx, service, info.ID)
			if err != nil || progress.Status != status.Status || progress.Processed != status.Processed || progress.Failed != status.Failed || progress.Rows != nil {
				t.Fatalf("progress = %+v, err = %v", progress, err)
			}
			other := NewService(pool, dygo.Actor{UserID: actor.UserID + 1, Email: "other@example.test"})
			if _, err := dygo.ImportProgress(ctx, other, info.ID); err == nil {
				t.Fatal("another user could read import progress")
			}
			row := status.Rows[0]
			if row.Status != wantStatus || row.RowNumber != 1 {
				t.Fatalf("row outcome = %+v", row)
			}
			var records int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM "role" WHERE name = $1`, name).Scan(&records); err != nil {
				t.Fatal(err)
			}
			if records != wantSucceeded {
				t.Fatalf("created target Records = %d, want %d", records, wantSucceeded)
			}
			if tc.disable {
				if row.RecordID != 0 || !strings.Contains(row.Error, "disabled") {
					t.Fatalf("disabled employee outcome = %+v", row)
				}
			} else if tc.revoke {
				if row.RecordID != 0 || !strings.Contains(row.Error, "permission denied") {
					t.Fatalf("denied row = %+v, want permission failure without a target Record", row)
				}
			} else {
				created, err := store.GetRecordByIdentity(ctx, "core", "role", row.RecordID)
				if err != nil || created["name"] != name || row.Error != "" {
					t.Fatalf("created Record = %+v, row = %+v, error = %v", created, row, err)
				}
			}
			var executionStatus string
			if err := pool.QueryRow(ctx, `SELECT status FROM "job_execution" WHERE idempotency_key = $1`, "import:"+info.Name).Scan(&executionStatus); err != nil {
				t.Fatal(err)
			}
			if executionStatus != "succeeded" {
				t.Fatalf("processor status = %q, want succeeded", executionStatus)
			}
		})
	}
}

func TestPostgresImportResumesAfterOutcomeWriteFails(t *testing.T) {
	pool := testdb.Open(t)
	ctx := t.Context()
	if _, err := db.SyncMetadataSchema(ctx, pool, filepath.Join("..", "..")); err != nil {
		t.Fatal(err)
	}
	actor := dygo.Actor{Email: "manager@example.test", Administrator: true}
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (name,email,full_name,administrator) VALUES ($1,$1,'Manager',true) RETURNING id`, actor.Email).Scan(&actor.UserID); err != nil {
		t.Fatal(err)
	}
	service := NewService(pool, actor)
	var csv strings.Builder
	csv.WriteString("name,label,enabled\n")
	for i := 1; i <= batchSize+1; i++ {
		fmt.Fprintf(&csv, "test-%d,Test %d,\n", i, i)
	}
	// A duplicate and an empty required cell are permanent row failures.
	csv.WriteString("test-1,Duplicate,true\nmissing,,false\n")
	info, err := service.Start(ctx, dygo.ImportTarget{App: "core", Entity: "role"}, strings.NewReader(csv.String()), dygo.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Force a database error after the first target INSERT of the second
	// batch, exactly when its matching Import Row is marked successful.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`ALTER TABLE import_row ADD CONSTRAINT fail_outcome CHECK (row_number <> %d OR status <> 'succeeded')`, batchSize+1)); err != nil {
		t.Fatal(err)
	}
	job := dygo.JobExecution{Attempt: 1, MaxAttempts: 1, Records: dygodata.NewRecordData(pool, nil).WithAppScope(coreApp).AsSystem("test import")}
	payload := processPayload{ImportID: info.ID, ImportName: info.Name, Target: info.Target, Actor: actor}
	if err := process(ctx, job, payload); !dygo.IsRecordError(err, dygo.RecordErrorConstraintViolation) {
		t.Fatalf("expected outcome constraint failure, got %v", err)
	}
	state, err := service.Status(ctx, info.ID)
	if err != nil || state.Status != "failed" || state.Error == "" || state.Succeeded != batchSize || state.Rows[batchSize].Status != "queued" {
		t.Fatalf("failed checkpoint = %+v, %v", state, err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM role WHERE name LIKE 'test-%'`).Scan(&count); err != nil || count != batchSize {
		t.Fatalf("rollback left %d targets, want %d: %v", count, batchSize, err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE import_row DROP CONSTRAINT fail_outcome`); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- process(ctx, job, payload) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	state, err = service.Status(ctx, info.ID)
	if err != nil || state.Status != "failed" || state.Error != "" || state.Processed != info.TotalRows || state.Failed != 2 || state.Succeeded != batchSize+1 || state.Rows[batchSize].RecordID == 0 {
		t.Fatalf("resumed import = %+v, %v", state, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM role r JOIN import_row i ON i.record_id=r.id WHERE r.enabled AND i.status='succeeded'`).Scan(&count); err != nil || count != batchSize+1 {
		t.Fatalf("completed rows with a default-enabled role = %d: %v", count, err)
	}

	// Resolve Links by name. A missing target must not discard a valid row.
	links, err := service.Start(ctx, dygo.ImportTarget{App: coreApp, Entity: "user-role"},
		strings.NewReader("user,role\nmanager@example.test,missing\nmanager@example.test,test-1\n"), dygo.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := process(ctx, job, processPayload{ImportID: links.ID, ImportName: links.Name, Target: links.Target, Actor: actor}); err != nil {
		t.Fatal(err)
	}
	state, err = service.Status(ctx, links.ID)
	if err != nil || state.Failed != 1 || state.Succeeded != 1 || len(state.Rows) != 2 || state.Rows[0].Error == "" || state.Rows[1].RecordID == 0 {
		t.Fatalf("Link outcomes = %+v, %v", state, err)
	}
}
