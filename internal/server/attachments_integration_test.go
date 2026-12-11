package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/hapyco/dygo/internal/actions"
	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/files"
	"github.com/hapyco/dygo/internal/permissions"
	"github.com/hapyco/dygo/internal/testdb"
	"github.com/hapyco/dygo/pkg/dygo"
)

func TestPostgresCreateWithRequiredAttachment(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Open(t)
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, ".dygo/apps/core"), os.DirFS("../../apps/core")); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"config/queues.yml":     "queues: [{name: default, concurrency: 4}]",
		"apps/expenses/app.yml": "name: expenses\nlabel: Expenses\nversion: 0.1.0",
		"apps/expenses/entities/receipt/receipt.entity.yml": `label: Receipt
name: {strategy: manual, label: Reference}
fields:
  - {name: document, label: Document, type: attachment, required: true}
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

	auth := validFakeAuthStore()
	auth.user.Administrator = false
	auth.user.Email = "submit@example.com"
	if err := pool.QueryRow(ctx, `INSERT INTO "user"(name,email,full_name) VALUES ($1,$1,'Submitter') RETURNING id`, auth.user.Email).Scan(&auth.user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE app SET status='active' WHERE name IN ('core','expenses');
		INSERT INTO role(name,label) VALUES ('submit','Submit');
		INSERT INTO user_role(name,user_id,role_id)
			SELECT 'submit',u.id,r.id FROM "user" u, role r WHERE u.name='submit@example.com' AND r.name='submit';
		INSERT INTO permission(name,entity_id,role_id,read,"create",field_rules)
			SELECT 'submit',e.id,r.id,true,true,'{"deny-write":["document"]}'
			FROM entity e, role r WHERE e.name='expenses.receipt' AND r.name='submit'`); err != nil {
		t.Fatal(err)
	}
	blobs, err := files.NewLocalBlobStore(root)
	if err != nil {
		t.Fatal(err)
	}
	checker := permissions.NewChecker(pool)
	service := files.NewService(pool, blobs, nil, checker, nil)
	router := NewRouter(Options{Auth: auth, Metadata: db.NewMetadataReader(pool), Permissions: checker,
		Records: db.NewRecordStore(pool), Files: service})
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("data", `{"name":"expense"}`); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile("document", "receipt.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "receipt"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	post := func(contentType, payload string, want int) {
		t.Helper()
		request := authenticatedRequest(http.MethodPost, "/api/v1/records/receipt", payload)
		request.Header.Set("Content-Type", contentType)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("got %d, want %d: %s", response.Code, want, response.Body.String())
		}
	}
	post(form.FormDataContentType(), body.String(), http.StatusForbidden)
	if _, err := pool.Exec(ctx, `UPDATE permission SET field_rules='{}',actions='["submit"]' WHERE name='submit'`); err != nil {
		t.Fatal(err)
	}
	post("application/json", `{"data":{"name":"missing"}}`, http.StatusUnprocessableEntity)
	post(form.FormDataContentType(), body.String(), http.StatusCreated)
	post(form.FormDataContentType(), body.String(), http.StatusConflict)
	post("application/json", `{"data":{"name":"reuse","document":"1"}}`, http.StatusUnprocessableEntity)

	// A successful nested create must still roll back if its action fails.
	cancel := errors.New("cancel receipt")
	registry := &actions.Registry{}
	definition := dygo.EntityActionDefinition{Name: "submit", Label: "Submit", Selection: dygo.ActionSelectionCollection}
	err = registry.RegisterEntity("expenses", "receipt", definition, func(ctx context.Context, call dygo.EntityActionCall) (any, error) {
		_, err := dygo.CreateWithAttachments(ctx, call.Files, "expenses", "receipt",
			dygo.RecordInput{"name": []byte(`"cancelled"`)},
			map[string]dygo.FileUpload{"document": {Filename: "receipt.txt", Size: 4, Body: bytes.NewBufferString("test")}},
		)
		if err != nil {
			return nil, err
		}
		return nil, cancel
	})
	if err != nil {
		t.Fatal(err)
	}
	executor := actions.Executor{DB: pool, Registry: registry, Authorizer: checker, Files: service}
	actor := dygo.Actor{UserID: auth.user.ID, Email: auth.user.Email}
	if _, err := executor.Execute(ctx, "receipt", "submit", actor, nil, nil); !errors.Is(err, cancel) {
		t.Fatalf("action error = %v, want cancellation after create", err)
	}
	var total, bound int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(r.id) FROM file f LEFT JOIN expenses_receipt r
		ON r.id=f.record_id AND r.document=f.id::text AND f.actor_id=$1 AND f.private
		AND f.app='expenses' AND f.entity='receipt' AND f.field='document'`, auth.user.ID).Scan(&total, &bound); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadDir(filepath.Join(root, "private"))
	if err != nil || total != 1 || bound != 1 || len(stored) != 1 {
		t.Fatalf("files=%d, bound=%d, blobs=%d, error=%v", total, bound, len(stored), err)
	}
}
