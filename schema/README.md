# Schema

`services/api` owns schema migration. Workers must treat the schema as already applied and fail clearly if required columns are missing.

## Additive-Only Rule

Allowed:

- `CREATE TABLE`
- `ALTER TABLE ... ADD COLUMN` with nullable/defaulted columns
- `CREATE INDEX`
- `CREATE VIRTUAL TABLE`
- `CREATE TRIGGER`

Allowed by narrow carve-out (operator-ruled 2026-08-05, BYOK slice —
strict-widening only):

- widening a `CHECK` constraint's value list to a STRICT SUPERSET of the
  previous list. Every existing row must pass the new constraint by
  construction; narrowing or reshaping a constraint stays forbidden.
  Realization per engine: PostgreSQL replaces the constraint in place
  (`DROP CONSTRAINT` + `ADD CONSTRAINT`, superset makes validation
  instant); SQLite uses the documented rebuild pattern (new table with
  the widened constraint, column-complete copy, drop, rename, full index
  recreation) inside one transaction — precedent `0016_byok_provider.sql`.

Forbidden:

- dropping tables or columns
- renaming tables or columns
- changing column types, nullability, or defaults in place
- narrowing or reshaping constraints (only strict value-list widening is
  allowed, per the carve-out above)
- data-deleting repair migrations

## PostgreSQL Twin

Every migration lands in both `schema/` and `schema-pg/`, under the same name.
`schema-pg/0001_baseline.sql` covers `schema/0001` to `schema/0012`; after it,
`schema/` number N pairs with `schema-pg/` number N - 11 (`0013` with `0002`).

A new migration also raises `requiredSchemaVersion` in
`services/api/internal/db/store.go`. A program that writes the schema applies
its migrations or refuses to start, and that number is how it knows that the
schema directory it was given is older than the build. A store ahead of the
build stays usable.
Each file inserts its own number into `schema_version`: a file without that
seed is skipped silently. When one engine needs no change, its twin still
exists and carries only the seed.

- `make schema-parity` checks numbering, seeds and pairing without a database.
  It is part of `make test`.
- `make test-pg` applies both chains and compares columns, indexes, `CHECK`
  value lists and triggers. Objects that exist on one engine by design are
  listed in `services/api/internal/db/schema_twin_test.go`.

