package permissions

import (
	"path/filepath"
	"testing"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/testdb"
	"github.com/hapyco/dygo/pkg/dygo"
)

func TestPostgresReadManyMatchesIndividualChecks(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Open(t)
	if _, err := db.SyncMetadataSchema(ctx, pool, filepath.Join("..", "..")); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := pool.QueryRow(ctx, "INSERT INTO \"user\" (name,email,full_name,enabled) VALUES ('batch@example.test','batch@example.test','Batch',true) RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
 INSERT INTO role(name,label,enabled) VALUES ('batch-test','Batch',true);
 INSERT INTO user_role(name,user_id,role_id) SELECT 'batch',u.id,r.id FROM "user" u,role r WHERE u.name='batch@example.test' AND r.name='batch-test';
 INSERT INTO permission(name,entity_id,role_id,"read")
 SELECT 'batch-grant',e.id,r.id,true FROM entity e,role r WHERE e.name='core.role' AND r.name='batch-test';
 INSERT INTO page(name,app_id,key,label,path)
 SELECT 'core.batch-view',id,'batch-view','Batch view','/batch-view' FROM app WHERE name='core';
 INSERT INTO permission(name,page_id,role_id,"read")
 SELECT 'batch-page',pg.id,r.id,true FROM page pg,role r WHERE pg.name='core.batch-view' AND r.name='batch-test'
 `); err != nil {
		t.Fatal(err)
	}
	actor := dygo.Actor{UserID: id}
	resources := []dygo.Resource{
		{Kind: dygo.ResourceEntity, Name: "role"},
		{Kind: dygo.ResourceEntity, App: "core", Name: "role"},
		{Kind: dygo.ResourceEntity, Name: "user"},
		{Kind: dygo.ResourcePage, App: "core", Name: "batch-view"},
		{Kind: dygo.ResourcePage, App: "studio", Name: "batch-view"},
		{Kind: dygo.ResourceEntity, Name: "missing"},
		{Kind: dygo.ResourceEntity, Name: "role"},
	}
	checker := NewChecker(pool)
	for _, admin := range []bool{false, true} {
		actor.Administrator = admin
		batch, err := checker.CheckReadMany(ctx, actor, resources)
		if err != nil {
			t.Fatal(err)
		}
		if !admin && (!batch[0] || !batch[3] || batch[4]) {
			t.Fatalf("unexpected Entity or Page grants: %v", batch)
		}
		for i, resource := range resources {
			decision, err := checker.Check(ctx, Request{Actor: actor, Resource: resource, Action: ActionRead})
			if err != nil || batch[i] != decision.Allowed {
				t.Fatalf("admin %v resource %+v batch=%v decision=%+v err=%v", admin, resource, batch[i], decision, err)
			}
		}
	}
}
