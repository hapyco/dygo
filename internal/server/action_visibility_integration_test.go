package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/hapyco/dygo/internal/actions"
	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/permissions"
	"github.com/hapyco/dygo/internal/testdb"
	"github.com/hapyco/dygo/pkg/dygo"
)

func TestPostgresActionMetadataRespectsEntityGrants(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Open(t)
	if _, err := db.SyncMetadataSchema(ctx, pool, filepath.Join("..", "..")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE app SET status='active' WHERE name='core';
		INSERT INTO "user"(name,email,full_name) VALUES
			('employee@example.com','employee@example.com','Employee'),
			('manager@example.com','manager@example.com','Manager');
		INSERT INTO role(name,label) VALUES ('employee','Employee'), ('manager','Manager');
		INSERT INTO user_role(name,user_id,role_id)
			SELECT u.name,u.id,r.id FROM "user" u JOIN role r ON r.name = split_part(u.name,'@',1)
			WHERE u.name IN ('employee@example.com','manager@example.com');
		INSERT INTO permission(name,entity_id,role_id,read,actions)
			SELECT 'role-' || r.name, e.id, r.id, true,
				CASE WHEN r.name='manager' THEN '["approve","reject"]'::jsonb ELSE '[]'::jsonb END
			FROM entity e, role r WHERE e.name='core.role' AND r.name IN ('employee','manager')`); err != nil {
		t.Fatal(err)
	}
	registry := &actions.Registry{}
	for _, name := range []string{"approve", "reject"} {
		definition := dygo.EntityActionDefinition{Name: name, Label: name, Selection: dygo.ActionSelectionRecord}
		if err := registry.RegisterEntity("core", "role", definition, func(context.Context, dygo.EntityActionCall) (any, error) {
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checker := permissions.NewChecker(pool)
	for _, tc := range []struct {
		name  string
		admin bool
		want  int
	}{{"employee", false, 0}, {"manager", false, 2}, {"employee", true, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			auth := validFakeAuthStore()
			auth.user.Administrator = tc.admin
			auth.user.Email = tc.name + "@example.com"
			if err := pool.QueryRow(ctx, `SELECT id FROM "user" WHERE name=$1`, auth.user.Email).Scan(&auth.user.ID); err != nil {
				t.Fatal(err)
			}
			router := NewRouter(Options{Auth: auth, Metadata: db.NewMetadataReader(pool), Permissions: checker, ActionRegistry: registry})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/entities/role/meta", ""))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
			}
			var envelope struct {
				Data struct {
					Actions []dygo.EntityActionDefinition `json:"actions"`
				} `json:"data"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if len(envelope.Data.Actions) != tc.want {
				t.Fatalf("actions = %+v, want %d", envelope.Data.Actions, tc.want)
			}
		})
	}
}
