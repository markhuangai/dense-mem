# PostgreSQL migration history

New SQL goes in the latest stable major/minor directory. After the first
stable release on a new line, advance `CURRENT_RELEASE` in the shared
[directory policy](../../scripts/postgres-migration-release.sh) in a reviewed
change before adding more migrations. For example, v2.9.0 selects `v2_9`.
Patch releases and prereleases leave the destination unchanged. Both scripts
read this value even in a checkout without release tags.

From the repository root, generate a file, complete the review notes and
replace the placeholder with the migration. Then validate against the base.

```sh
./scripts/new-postgres-migration.sh add_example_index
./scripts/check-postgres-migrations.sh origin/main
```

Keep every released file at its original path with its original name and
bytes. A new number must be unique and greater than the highest version on
the base across **all** directories. Goose applies one numeric history.
The directory affects neither runtime ordering nor the MCP contract.

## V3 installer

The [offline upgrade decision](../../adr/architecture.md#offline-upgrades)
sets v2.9.9 as the final v2 checkpoint. Its last ordinary version is
`20261223120001`. Keep the 174 deployed files and their explicit historical Go
executors available to regression fixtures and the pinned installer. A v3
server uses only [the manifest](v3.sha256). The v2.9 directory remains the
destination until stable v3 changes the release policy.

- `20261226010001` is the transactional entry. On an empty database it creates
  the verified schema and initializes settings, security, private state, Topic
  and heading maintenance and the UTC operation-log partitions. It records
  `v3_fresh`. A completed checkpoint retains all history and receives
  `v3_upgrade`. Both paths publish the compatible marker under forced RLS in the
  Goose transaction. Neither repeats the Evidence reset.
- `20260917010001` and `20261226010000` are separate control-retirement
  versions. Ordinary startup leaves all eight detached tables in place unless
  the matching retirement is already recorded. The explicit
  `migration-control-retirement` command completes ordinary migrations first.
  Only run it on a separately authorized, stopped installation with the
  required approvals, evidence and five gates. Restore the verified backup
  before reopening writes or repair forward afterward.
- Add future Goose SQL to the manifest in numeric order with SHA-256 hashes
  relative to this directory. Update the catalog checks for each affected
  prefix, including supported restore and index shapes. Exercise both origins,
  interrupted startup, status and restart. Down cannot cross the entry.

### Reference and recovery

The [embedded SQL sections](../../internal/storage/postgres/v3schema/) form
one ordered PostgreSQL 18.4, pgvector 0.8.2 schema snapshot. They follow the
[partition executor](../../internal/storage/postgres/operation_log_partition_migration.go)
pattern. The entry pins their combined SHA-256 in lexical filename order.
The build and startup both verify it. Keep the sections immutable with the
entry. The runtime image contains the sections in the server executable and
only the manifest and its listed scripts in `/app/migrations/postgres`.

The reference was extracted with `pg_dump --schema-only` from a restricted
owner's completed v2.9.9 database. It omits database-specific owner commands,
dump session commands, Goose's own table and sequence and the rotating
partitions. Preserve routine bodies byte for byte, including historical
whitespace. The Go executor builds the dated partitions through the same
function used by v2. The independent schema comparison inspects both live
and restored catalogs. PostgreSQL 18 can regenerate constraint names and
reparse array casts and nested conditions on restore. The installer recognizes
each object's original and restored rendering. A restore can predate later
v2 migrations. It checks partition bounds and generated ANN indexes against
live state separately. Disposable seed restores reapply the six PUBLIC
revocations omitted by portable dumps before server startup. Only the exact
pair of deny-only maintenance triggers is recognized on those copies.

Before upgrading, close ingress, stop all writers and DDL, and restore-test
a matching offline backup. The exact pinned source revisions and images are in
[the offline rehearsal](../../scripts/verify-v3-installer.sh). Convert v1
through v2.1.2, complete released v2.8.0 where needed, then run v2.9.9.
Keep each archive, its checksums, Go executors, recovery instructions and
backup together. A matching pre-change RC qualifies by state. Never remove
Goose rows, forge receipts or downgrade a v3 database in place. Refused or
interrupted starts report the last verified checkpoint and recovery action
in protected logs. Reopen writes only after a successful cold restart and
data, authority and access checks. Use forward repair after reopening.
