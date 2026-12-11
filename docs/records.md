# Records

Records are saved data created from an Entity.

dygo's first Record runtime is generic. It uses persisted Core metadata to map Entity route slugs, app-scoped Entity identity, and Field names to PostgreSQL tables and columns, so the framework does not need handwritten handlers for each Entity.

Prepare the database before using the Record API:

```sh
dygo db prepare
dygo dev
```

Record API routes require a valid `dygo_session` cookie from the auth API and an allowed Entity permission.

`{entity}` is the Entity slug. It defaults to the file-derived Entity key, but apps can set `route.slug` to keep URLs stable when multiple apps define the same Entity key.

## API

```txt
GET    /api/v1/records/{entity}?limit=50&offset=0&status:eq=Open&sort=-created-at,name
GET    /api/v1/records/{entity}/{id}
GET    /api/v1/records/{entity}/name/{name}
GET    /api/v1/records/{entity}/single
GET    /api/v1/records/{entity}/export
GET    /api/v1/records/{entity}/{id}/activity?limit=50&offset=0
POST   /api/v1/records/{entity}/{id}/activity
POST   /api/v1/records/{entity}
POST   /api/v1/records/{entity}/actions/{action}
PATCH  /api/v1/records/{entity}/{id}
PATCH  /api/v1/records/{entity}/single
DELETE /api/v1/records/{entity}/{id}
```

List endpoints default to `limit=50` and `offset=0`. The maximum limit is `2500`. Records are ordered by `id ASC` unless `sort` is provided.

Use `GET /api/v1/records/{entity}/name/{name}` to read exactly one Record by its stable system `name`. URL-encode `{name}` as a path segment.

For Entities marked `is-single: true`, use `GET /api/v1/records/{entity}/single` and `PATCH /api/v1/records/{entity}/single`. dygo owns the singleton Record name and seeds the one allowed row during metadata sync. Normal list, create, and delete operations return `invalid_request` for Single Entities.

Filters use direct operator-bearing Field query params:

```txt
GET /api/v1/records/lead?status:eq=Open&enabled:eq=true
GET /api/v1/records/lead?amount:gte=10&amount:lte=100
GET /api/v1/records/lead?name:contains=smith
GET /api/v1/records/lead?closed-at:empty
```

Filters support visible DB-backed Fields and system fields: `id`, `name`, `created-at`, and `updated-at`. The reserved query params `limit`, `offset`, and `sort` cannot be used as HTTP filter names in v1. Write-only fields such as `password` and `secret`, and non-storage fields such as `collection`, cannot be filtered.

Sorting uses a comma-separated `sort` value. Prefix a field with `-` for descending order:

```txt
GET /api/v1/records/lead?sort=-created-at,name
```

dygo appends `id ASC` as a deterministic tie-breaker unless `id` is already in the sort list. `meta.count` is the number of Records in the returned page, not a total matching row count.

JSON create and update requests use a `data` envelope.

```json
{"data":{"email":"a@example.com","full-name":"A User"}}
```

Responses also use envelopes:

```json
{"data":{"id":1,"name":"a@example.com","email":"a@example.com"}}
```

```json
{"data":[],"meta":{"limit":50,"offset":0,"count":0}}
```

Errors use the same API error shape as the metadata API:

```json
{"error":{"code":"validation_error","message":"required field is missing","details":{"field":"email"}}}
```

## Create a Record with attachments

Studio keeps selected files in the new Record form until you select **Create record**.
You can clear a selection or cancel the form without uploading a file. If validation
fails, correct the form and submit it again. Studio keeps the selection for the retry.

For an API client, send `multipart/form-data` to `POST /api/v1/records/{entity}`.

- Send one text part named `data`. Use a JSON object such as `{"name":"R-100"}`.
- Send one file part per top-level attachment Field. Use the Field name as the part name.
- Omit these Fields from `data`. The create API rejects existing File IDs.
- Limit each file to 100 MiB and the complete request to 101 MiB.

dygo checks create permission, Field access and required values. It saves the
Record, private File metadata and Activity in one transaction. Each File records
the user, Record and Field. A failed create rolls back the database changes and
removes the uploads. If the connection fails during commit and the outcome is
unknown, dygo keeps the files to protect a possible successful save.

For saved Records and Single Entities, use the existing file upload endpoint.

## CSV imports

Use **Import CSV** in Studio or send a multipart request to
`POST /api/v1/imports` with `app`, `entity`, and `file`. Start a worker with
`dygo worker`. The submitter and Administrators can read progress and row
errors at `GET /api/v1/imports/{id}`. Use `?summary=true` to check the status
and counters without loading the rows.

Use unique Field names in the header and up to 50,000 data rows. Supply
`name` for manual naming. Use Record names for Links. Empty cells omit the
Field, so defaults and required Field rules apply. Exclude write-only Fields,
fetched values and attachments. Use the Record form for a required attachment.

Each row creates a Record. The worker checks the submitter's current access
and saves each row outcome. A disabled account cannot create Records. If a row
fails validation or violates a constraint, the worker continues. The Import
shows **failed** even if some Records were created. Correct and upload only
the failed rows.

Workers lock the Import and commit up to 50 rows, their outcomes and progress
in one transaction. If a Job fails before completion, retry that Job to resume
from the last commit. The same Import skips completed rows. For external
effects, use a Job with an idempotency key.

### Repeat uploads

Studio checks previous uploads by the same user to the same App and Entity.
Select **View previous import** to see progress and errors. Select **Import
again** only if you want to create Records again. Existing Records are never
updated. Unique constraints still apply.

The server computes a SHA-256 fingerprint from the mapped Field names and
row values. Column order, file names, quoting and line endings do not affect
the match. Row order matters. Run `dygo db migrate` after updating Core.
Imports created before the migration have no fingerprint.

Send a unique `Idempotency-Key` header with each new submission. Reuse it
when retrying the same request. The key is optional and scoped to the same
user, App and Entity. The response contains the Import summary.

| HTTP response | Result |
| --- | --- |
| 202 | A new Import was queued. |
| 200 with `replayed: true` | The key matches an accepted request. Use the original Import ID. |
| 200 with `duplicate: true` | The content matches a previous Import. No new Job was queued. |
| 409 | The key was used for other data or the confirmation does not match the upload. |

After confirmation, send the same mapped file with a fresh key and the
multipart field `previous-import` set to the returned ID. If another user
session already confirmed that Import, the response shows the newer duplicate.
See [CSV imports in the SDK](sdk.md#csv-imports).

## Field Names

JSON uses dygo metadata names, not SQL column names.

Examples:

```txt
full-name -> "full-name"
started-at -> "started-at"
user link field -> "user"
```

System fields are returned as:

```txt
id
name
created-at
updated-at
```

`id` is dygo's internal numeric identity. `name` is the stable Record identifier generated from Entity `name` metadata. System fields cannot be written in update request bodies. Create request bodies may include `name` only when the Entity explicitly uses `name.strategy: manual`; otherwise dygo generates `name` during create, including format names such as `{app}.{key}`.

## Supported Fields

Record runtime v1 supports DB-backed fields:

```txt
text
email
phone
password
secret
long-text
int
bigint
decimal
currency
boolean
date
datetime
time
select
link
attachment
json
```

`password` fields accept plaintext strings in create and update requests, hash them before storage, and are never returned in list or detail responses.

`collection` fields are parent-owned child row arrays. List endpoints do not include collection arrays, but detail, create, and update responses do.

```json
{
  "data": {
    "status": "New",
    "contacts": [
      {"id": 10, "name": "r4Z...", "email": "a@example.com", "full-name": "A Contact"}
    ]
  }
}
```

Create inserts the parent Record first, then inserts collection rows in the submitted array order. Update treats a submitted collection field as the desired full child row set for that parent:

- rows with `id` patch existing owned rows, so omitted child fields are left unchanged
- rows without `id` insert new child rows
- existing owned rows omitted from the submitted array are deleted
- array order rewrites child row `ordinal` starting at `1`
- omitting the collection field on update leaves it unchanged
- `[]` clears optional collections

Required collection fields must include at least one row on create and whenever submitted on update. dygo rejects more than `500` rows per collection field per parent Record. Direct normal Record endpoints for collection row Entities return `invalid_request`; collection rows are only accessed through the parent Record.

## Activity History

Generic Record mutations write append-only `activity` Records in the same transaction:

```txt
create -> Activity with a visible Record snapshot
update -> Activity with field-level changes
delete -> Activity with the deleted visible Record snapshot
```

Write-only fields such as `password` are recorded by field name only with `redacted: true`; their values are not stored in Activity. Activity is the product timeline/history stream for v1, not a compliance-grade audit log.

Scoped Activity can be read for one Entity/Record pair:

```txt
GET /api/v1/records/{entity}/{id}/activity?limit=50&offset=0
```

Comments can be added to the same timeline:

```txt
POST /api/v1/records/{entity}/{id}/activity
{"message":"..."}
```

The caller must have `update` permission on the target Record. A successful request returns `201` with `{ "data": { "created": true } }`.

The endpoint returns newest-first Activity ordered by `created-at DESC, id DESC`:

```json
{"data":[],"meta":{"limit":50,"offset":0,"count":0}}
```

Activity lookup requires the live target Record, authentication, and `read` permission on the target Entity with the target Record ID. It does not require generic `activity` Entity permission.

Activity items include `id`, `created-at`, `entity`, `record-id`, `kind`, `operation`, `status`, `title`, `message`, `actor`, `changes`, `snapshot`, and `details`. `actor` is `null` when no user caused the change, otherwise it contains `id`, `email`, and `full-name`.

## Boundaries

`PATCH` is dygo's update operation and only changes fields included in the request body. `PUT` is not part of v1.

`DELETE` performs a hard delete in v1. For parent Records with collection fields, dygo deletes owned collection rows in the same transaction before deleting the parent row.

This layer requires authentication and checks Entity permissions through the single internal permission engine.

Permission mapping:

```txt
list/detail -> read
create -> create
update -> update
delete -> delete
```

Administrator users are privileged through the permission engine.

The permission engine applies row conditions, owner rules, and field read/write restrictions to Record access. Collection fields use the parent Record's field restrictions. See [Access](access.md) for policy metadata.

Studio supports private saved filters. See [Studio](studio.md). Sharing and saved views remain separate follow-up work.

## Secret fields

A `secret` field accepts a non-empty string and stores age ciphertext in a
nullable `<field>_encrypted` text column. Field names use the normal kebab-case
to snake_case storage conversion. Encryption is randomized and bound to the
App, Entity, and field identity. It is separate from password hashing.

Omit a secret field to keep its value. Send `null` to clear an optional field.
Empty strings and clearing required fields are rejected. Required fields must
be supplied when creating a Record. Adding a required secret to existing Records
does not populate them; provision their values explicitly. No existing text or
password values are converted automatically.

Generic Record reads, mutation responses, exports, and Activity snapshots omit
both plaintext and ciphertext. Secret fields cannot have defaults, indexes,
uniqueness, checks, fetch rules, filters, sorts, grouping, aggregates, or naming
roles. Fixtures cannot supply secret values.

`GET /api/v1/records/{entity}/{id}/secret-status` returns presence only:

```json
{"data":{"fields":{"token":true},"collections":{"connections":{"42":{"token":false}}}}}
```

This endpoint requires normal Record read permission and applies row and field
read rules. Collection status uses the parent's collection-field permission.
Use the saved Record ID for Single Entities. There is no HTTP reveal endpoint.

Studio shows presence, a masked replacement input, and a Clear control for
optional fields. An untouched or emptied input does not replace the saved value.
A failed status request displays an error rather than reporting an unset value.

Hooks do not receive submitted secrets, including secrets in collection rows.
They may edit other submitted values. They cannot inject secret fields into Hook
input. Collection rows containing secret metadata retain their submitted row
structure and order during Hooks; use explicit Record operations for structural
changes. After-write Hooks can use the system SDK to decrypt persisted values.
