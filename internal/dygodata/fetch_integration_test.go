package dygodata_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/hapyco/dygo/internal/app/manifest"
	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/dygodata"
	"github.com/hapyco/dygo/internal/entity/catalog"
	"github.com/hapyco/dygo/internal/entity/fieldtype"
	"github.com/hapyco/dygo/internal/entity/schema"
	"github.com/hapyco/dygo/internal/project"
	"github.com/hapyco/dygo/internal/testdb"
	"github.com/hapyco/dygo/pkg/dygo"
)

func TestPostgresActorFetchedFieldsEnforceTargetPermissions(t *testing.T) {
	pool := testdb.Open(t)
	ctx := t.Context()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := project.LoadRuntimeMetadata(root)
	if err != nil {
		t.Fatal(err)
	}
	metadata.Apps = append(metadata.Apps, manifest.LoadedApp{Manifest: manifest.Manifest{Name: "fetchtest", Label: "Fetch Test", Version: "0.1.0"}})
	entity := func(name string, fields ...schema.Field) catalog.LoadedEntity {
		return catalog.LoadedEntity{AppName: "fetchtest", Entity: schema.Entity{Name: name, Label: name, Naming: schema.Naming{Strategy: schema.NamingStrategyManual}, Fields: fields}}
	}
	customer := schema.Field{Name: "customer", Label: "Customer", Type: "link", Options: fieldtype.Options{Entity: "customer"}}
	title := schema.Field{Name: "title", Label: "Title", Type: "text", Fetch: &schema.Fetch{From: "customer.title"}}
	user := schema.Field{Name: "user", Label: "User", Type: "link", Options: fieldtype.Options{App: "core", Entity: "user"}}
	privateOrder := entity("private-order", user, customer, title,
		schema.Field{Name: "source", Label: "Source", Type: "link", Options: fieldtype.Options{Entity: "private-order"}},
		schema.Field{Name: "copied", Label: "Copied", Type: "text", Fetch: &schema.Fetch{From: "source.title"}},
	)
	privateOrder.Entity.IsPrivate = true
	privateOrder.Entity.PrivateOwnerField = "user"
	metadata.Entities = append(metadata.Entities,
		entity("customer", schema.Field{Name: "title", Label: "Title", Type: "text"}),
		entity("order", customer, title,
			schema.Field{Name: "assigned", Label: "Assigned", Type: "link", Options: fieldtype.Options{App: "core", Entity: "user"}},
			schema.Field{Name: "note", Label: "Note", Type: "text"},
		),
		privateOrder,
	)
	live, err := db.InspectLiveSchema(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := db.BuildMetadataSchemaPlan(metadata.Entities, live)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = db.ApplyMetadataTx(ctx, tx, plan, metadata); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE app SET status='active' WHERE name IN ('core','fetchtest')`); err != nil {
		t.Fatal(err)
	}
	var userID, roleID int64
	if err = pool.QueryRow(ctx, `INSERT INTO "user" (name,email,full_name) VALUES ('fetch@example.com','fetch@example.com','Fetch User') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `INSERT INTO role (name,label) VALUES ('fetch-role','Fetch Role') RETURNING id`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO user_role (name,user_id,role_id) VALUES ('fetch-role', $1, $2)`, userID, roleID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO permission (name,entity_id,role_id,read,"create",update,"when") SELECT 'order-policy',id,$1,true,true,true,'{"match":"all","conditions":[{"field":"record.assigned","equals":"actor.user"}]}' FROM entity WHERE name='fetchtest.order'`, roleID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO permission (name,entity_id,role_id,read) SELECT 'customer-policy',id,$1,true FROM entity WHERE name='fetchtest.customer'`, roleID); err != nil {
		t.Fatal(err)
	}
	base := dygodata.NewRecordData(pool, nil)
	if _, err := base.Create(ctx, "fetchtest", "customer", dygo.RecordInput{"name": json.RawMessage(`"other"`), "title": json.RawMessage(`"Other"`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := base.Create(ctx, "fetchtest", "customer", dygo.RecordInput{"name": json.RawMessage(`"customer"`), "title": json.RawMessage(`"Visible"`)}); err != nil {
		t.Fatal(err)
	}
	// The public contract must be the same inside and outside a transaction.
	for _, inTransaction := range []bool{false, true} {
		check := func(records dygo.RecordData) error {
			_, err := records.Get(ctx, "fetchtest", "customer", 999999)
			if !dygo.IsRecordError(err, dygo.RecordErrorNotFound) {
				t.Fatalf("missing record error = %v", err)
			}
			_, err = records.Create(ctx, "fetchtest", "customer", dygo.RecordInput{"name": json.RawMessage(`"customer"`)})
			if !dygo.IsRecordError(err, dygo.RecordErrorConstraintViolation) {
				t.Fatalf("duplicate record error = %v", err)
			}
			return err
		}
		if inTransaction {
			err = base.Transaction(ctx, func(_ context.Context, records dygo.RecordData) error { return check(records) })
		} else {
			err = check(base)
		}
		if !dygo.IsRecordError(err, dygo.RecordErrorConstraintViolation) {
			t.Fatalf("transaction=%t, error=%v", inTransaction, err)
		}
	}
	actor := base.AsActor(dygo.Actor{UserID: userID, Email: "fetch@example.com"})
	input := func(name string) dygo.RecordInput {
		return dygo.RecordInput{"name": json.RawMessage(fmt.Sprintf("%q", name)), "assigned": json.RawMessage(`"fetch@example.com"`), "customer": json.RawMessage(`"customer"`)}
	}
	record, err := actor.Create(ctx, "fetchtest", "order", input("allowed"))
	if err != nil || record["title"] != "Visible" {
		t.Fatalf("allowed fetch = %v, %v", record, err)
	}
	updated, err := actor.Update(ctx, "fetchtest", "order", record["id"].(int64), dygo.RecordInput{"note": json.RawMessage(`"edited"`)})
	if err != nil || updated["title"] != "Visible" {
		t.Fatalf("update with unchanged link = %v, %v", updated, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE permission SET read=false WHERE name='customer-policy'`); err != nil {
		t.Fatal(err)
	}
	assertRecordError := func(err error, code string) {
		t.Helper()
		var recordErr dygo.RecordError
		if !errors.As(err, &recordErr) || recordErr.Code != code {
			t.Fatalf("error = %v, want Record error %s", err, code)
		}
	}
	if _, err := actor.Create(ctx, "fetchtest", "order", input("denied-row")); err != nil {
		assertRecordError(err, db.RecordErrorNotFound)
	} else {
		t.Fatal("target Entity denial was ignored")
	}
	if _, err := pool.Exec(ctx, `UPDATE permission SET read=true,field_rules='{"deny-read":["title"]}' WHERE name='customer-policy'`); err != nil {
		t.Fatal(err)
	}
	_, err = actor.Create(ctx, "fetchtest", "order", input("denied-field"))
	assertRecordError(err, db.RecordErrorPermissionDenied)
	_, err = actor.Update(ctx, "fetchtest", "order", record["id"].(int64), dygo.RecordInput{})
	assertRecordError(err, db.RecordErrorPermissionDenied)
	private := base.AsPrivate(dygo.Actor{UserID: userID, Email: "fetch@example.com"}, "test private access")
	privateInput := dygo.RecordInput{"name": json.RawMessage(`"private"`), "user": json.RawMessage(`"fetch@example.com"`), "customer": json.RawMessage(`"customer"`)}
	_, err = private.Create(ctx, "fetchtest", "private-order", privateInput)
	assertRecordError(err, db.RecordErrorPermissionDenied)
	if _, err := pool.Exec(ctx, `UPDATE permission SET field_rules='{}' WHERE name='customer-policy'`); err != nil {
		t.Fatal(err)
	}
	privateRecord, err := private.Create(ctx, "fetchtest", "private-order", privateInput)
	if err != nil || privateRecord["title"] != "Visible" {
		t.Fatalf("private fetched Record = %v, %v", privateRecord, err)
	}
	// Private links must still enforce ownership for administrators.
	privateInput["source"] = json.RawMessage(`"private"`)
	privateInput["name"] = json.RawMessage(`"copy"`)
	copyRecord, err := private.Create(ctx, "fetchtest", "private-order", privateInput)
	if err != nil || copyRecord["copied"] != "Visible" {
		t.Fatalf("owner fetch = %v, %v", copyRecord, err)
	}
	var otherID int64
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (name,email,full_name,administrator) VALUES ('other@example.com','other@example.com','Other',true) RETURNING id`).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	other := base.AsPrivate(dygo.Actor{UserID: otherID, Email: "other@example.com", Administrator: true}, "other owner")
	privateInput["user"] = json.RawMessage(`"other@example.com"`)
	privateInput["name"] = json.RawMessage(`"denied"`)
	_, err = other.Create(ctx, "fetchtest", "private-order", privateInput)
	assertRecordError(err, db.RecordErrorNotFound)
}
