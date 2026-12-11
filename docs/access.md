# Access

Status: v1 implementation decision log.

Current runtime still reads live Core `role`, `user-role`, and `permission` Records from the database. This document records the access authoring model.

## Fetched Field access

When an actor creates or updates a Record, each linked Record used by a
`fetch.from` path must pass the target Entity's read policy. This includes the
row and every Field used by the path. A missing Record or denied Field fails
the mutation. dygo checks each path segment inside the mutation transaction.
Collection rows use the parent Record's access mode. In private access,
each private target must belong to the same actor, including administrators.
Public targets still require the actor's read permission. Trusted system
access retains its existing access mode.

## Decided

- Access is the umbrella name for app authorization metadata.
- App access metadata lives under `apps/<app>/access/`.
- App role vocabulary lives in `apps/<app>/access/_roles.yml`.
- Entity access metadata lives in `apps/<app>/access/<entity>.access.yml`.
- Cross-app Entity access metadata lives in `apps/<contributor>/access/<target-app>/<entity>.access.yml`.
- Page access metadata lives in `apps/<app>/access/<page>.page.access.yml`.
- Use `_roles.yml`, not `roles.yml`, because it is an app-level access file inside a folder where normal files are Entity access files.
- Use `<entity>.access.yml`, not `<entity>.policy.yml`, because the file contributes access policy for that Entity.
- Do not use `apps/<app>/permissions/` or `entities/<entity>/permissions.yml` for the target model.
- `_roles.yml` defines roles contributed by that app, not Entity grants.
- `_roles.yml` uses top-level `roles`.
- `_roles.yml` role items require `name` and `label`.
- `_roles.yml` role item `description` is optional.
- `<entity>.access.yml` contributes access policy for one Entity.
- The first access section inside an Entity access file is singular `policy`.
- Do not use separate `permissions` and `policies` sections in v1.
- Keep `permission` as the Core runtime grant concept, but use `policy` as the access metadata section name.
- A v1 policy item requires `role` and `can`.
- A v1 policy item may include `override`.
- Do not add `description` to policy items in v1.
- A policy item can use `when` for row access.
- Dygo validates `when` as metadata and compiles it into the SQL scope for each Record operation.
- Apps cannot provide permission SQL, Go callbacks, or JavaScript.
- Relationship equality uses `record.<link-path>: actor.user`.
- Assignment membership uses an ordinary app Entity through `in.entity`, `in.value`, and `in.where`.
- The same compiled scope applies to list, direct read, count, aggregate, update, delete, action locks, and Link searches.
- Policy items can use `override: true` for manual conflict resolution.
- `override` applies to one policy item for one `(entity, role)`, not a whole Entity access file.
- `override` is a full replacement of the conflicting policy item, not a merge.
- Do not allow override chains.
- Do not allow more than one override for the same `(entity, role)` conflict group.
- `override` does not name another app or policy item.
- Removing a policy item that uses `override` recomputes the effective grant from the remaining policy metadata.
- If exactly one non-override policy item remains for the same `(entity, role)`, that item becomes effective normally.
- `permission.retired` marks permission Records ignored by the permission engine without hard-delete.
- After removals, access validation and apply evaluate the remaining policy metadata normally.
- Role names are global.
- Role names are globally unique across all apps.
- Role names must be kebab-case.
- Role names must not contain `/`.
- Apps can define roles, but defining a role does not scope that role to the app.
- Access files can reference any known global role.
- `dygo access validate` resolves known roles from loaded `_roles.yml` files.
- `dygo db migrate` resolves known roles from loaded `_roles.yml` files and existing database roles.
- Migration fails when a policy references a role that is not found in loaded `_roles.yml` files or existing database roles.
- Two apps cannot define the same role name.
- Role definitions do not record an owning app in the DB for v1.
- `role` remains a Core Entity in the database.
- Core `role.name` remains globally unique.
- `role` keeps `enabled` as the human/admin switch.
- `permission` remains a Core Entity in the database.
- Add `retired` to `permission`.
- Do not add `enabled` to `permission` in v1.
- The permission engine ignores retired grants.
- Core `role` and `permission` Records are runtime storage for access metadata, not ordinary fixture authoring.
- Runtime permission checks read database Records only.
- Access files are authoring metadata that create or update database permission Records through `dygo db migrate`.
- Policy items define full permission grants for `(entity, role)`.
- Access validation and apply resolve policy contributions into one effective permission grant per `(entity, role)`.
- The database stores only the final effective permission Record for each `(entity, role)`.
- `override` is YAML-only conflict resolution metadata.
- Access metadata does not model negative permission rules.
- Apps can define policy metadata for Entities owned by another app.
- Duplicate file-authored policy metadata for the same `(entity, role)` is invalid unless exactly one policy item has `override: true`.
- Do not merge duplicate policy metadata across apps in v1.
- Do not use app order, cascading, or last-writer-wins to resolve duplicate policy metadata in v1.
- Access validation should fail on unresolved duplicate policy metadata and suggest adding `override: true` when replacement is intentional.
- Future versioning and broader duplicate-record conflict behavior belongs to the broader metadata import system, not access-specific v1 rules.
- User-role assignments are runtime data, not app metadata.
- User-role assignments may still use explicit setup, demo, or environment fixtures until Studio/admin tooling owns them.
- `dygo access export` does not export user-role assignments.
- Normal user-role assignment changes belong to Studio, admin CLI, setup flows, or runtime code.
- User-role assignment fixtures are allowed for demo/setup data.
- Administrator remains a `user.administrator` flag, not a role.
- Base actions are `read`, `create`, `update`, `delete`, `export`, and `print`.
- `policy.can` accepts built-in actions and registered Entity action names.
- File-to-database sync happens through `dygo db migrate`.
- Database-to-file export happens through `dygo access export`.
- `dygo db migrate` and `dygo db prepare` apply access files idempotently.
- Migration creates or updates roles found in `_roles.yml`.
- Migration does nothing when a role disappears from `_roles.yml`; it does not disable or delete roles.
- Migration creates, updates, or un-retires permission Records for policy items found in access files.
- Migration infers file-owned permission Records from currently loaded access files.
- Migration does not retire permission Records by omission or delete them in v1.
- Migration leaves DB-only Studio-created permission Records alone in v1.
- `dygo access export` must receive an explicit destination app with `--in <app>`.
- Exported roles are written to `apps/<app>/access/_roles.yml` for the selected `--in` app.
- Role export only writes roles that are not already represented by any loaded `_roles.yml` file.
- Role export must not duplicate roles already contributed by another app.
- Policy export may also update `apps/<app>/access/_roles.yml` for the selected `--in` app.
- Policy export only writes roles referenced by the exported policy that exist in the database but are not represented by any loaded `_roles.yml` file.
- Policy export must not duplicate roles already contributed by another app.
- Policy export does not create `override: true` automatically in v1.
- Policy export may write policy metadata that creates an unresolved duplicate `(entity, role)`.
- Access validation and apply fail on unresolved duplicate policy metadata until the user manually adds `override: true`.
- Access export writes patch-style updates, not full-file replacements.
- Access export preserves unrelated roles and policy items.
- Access export only edits files under the selected `--in` app's `access/` folder.
- Access export updates matching role or policy items when found inside the selected `--in` app.
- Access export appends missing role or policy items when needed.
- Access export never edits another app's access files.
- Access export does not reorder whole files in v1.
- Do not add `dygo access import`.
- Apply access only through `dygo db migrate`.
- Do not expose `dygo permission` as a public CLI command.
- `dygo access explain <app>/<entity> --user <email> --action <action> [--record <id>]` reports roles, matching policies, row access, and denied fields without SQL.
- The access CLI surface is `validate`, `list`, `show`, `roles`, and `export`.
- `dygo generate app <app>` creates `apps/<app>/access/_roles.yml` by default.
- `dygo generate app <app> --no-access` skips the access folder.
- `dygo generate entity <app>/<entity>` creates `apps/<app>/access/<entity>.access.yml` by default.
- `dygo generate entity <app>/<entity> --no-access` skips the Entity access file.
- Generated access files are minimal skeletons.
- Entity generation does not create roles automatically.
- Fixture validation, migration, and export reject app-owned Core `role` and `permission` Records as Fixtures.
- Fixture validation, migration, and export share one central Fixture deny policy.
- The fixture deny policy should live under `internal/fixtures/`, not `internal/reserved/`.
- `internal/reserved/words.yml` stays limited to reserved naming collisions.
- Use one deny list for fixtures in v1; do not add restricted fixture categories yet.
- Collection Entities stay code-denied because that depends on Entity kind, not a static list.
- `core/user`, `core/user-role`, and `core/configuration` stay fixture-allowed for now.
- Core role and permission defaults live in access metadata, not fixtures.
- Entity metadata uses `entities/<entity>/<entity>.entity.yml`.
- The Entity metadata rename includes shape helpers, generators, validators, JSON Schemas, metadata loading, and docs.
- Reserved-name and fixture-eligibility extensions by apps are deferred beyond v1.
- Versioned metadata import and replacement behavior for duplicate authored Records is deferred beyond v1.
- Row-level and field-level access use the same validated policy AST.
- Use explicit app Entities for changing access assignments. Do not use a generic polymorphic User Permission table.

## Conditional examples

Manager relationship:

```yaml
policy:
  - role: manager
    can: [read, approve-leave]
    when:
      record.employee.reports-to.user: actor.user
```

Explicit department assignments:

```yaml
policy:
  - role: hr-officer
    can: [read, update]
    when:
      record.department:
        in:
          entity: user-department-access
          value: department
          where:
            user: actor.user
    fields:
      deny-read: [private-notes]
      deny-write: [status, approved-by]
```
