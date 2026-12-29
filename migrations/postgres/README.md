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

Keep every active migration at its original path with its original name and
bytes. The [v2 archive](#historical-regressions) is the sole exception. A new number must be unique and greater than the highest version on
the base across **all** directories. Goose applies one numeric history.
The directory affects neither runtime ordering nor the MCP contract.

## V3 installer

The [offline upgrade decision](../../adr/architecture.md#offline-upgrades)
sets v2.9.9 as the final v2 checkpoint. Its last ordinary version is
`20261223120001`. A v3 server reads only [the manifest](v3.sha256) and its
listed scripts. All four scripts in `v2_9` belong to v3. That directory remains
the destination until stable v3 changes the release policy.

Databases upgraded from v0.1.0 or v0.1.1 can retain all seven
[original Goose versions](https://github.com/markhuangai/dense-mem/tree/c54fd34173b8be2e4db340133fa23e0bdbfe28a7/migrations/postgres)
before the versions [renumbered for v1](https://github.com/markhuangai/dense-mem/commit/e4affcd8a086304a925e0a94e0078b521c0d2306).
Keep those rows in order. The complete v2.9.9 history and receipts are
required through integrity publication.

- `20261226010001` is the transactional entry. On an empty database it creates
  the verified schema and initializes settings, security, private state, Topic
  and heading maintenance and the UTC operation-log partitions. It records
  `v3_fresh`. A completed checkpoint retains all history and receives
  `v3_upgrade`. Both paths publish the compatible marker under forced RLS in the
  Goose transaction. Neither repeats the Evidence reset.
- `20261228010000` is the irreversible integrity step. Both paths require
  it before serving. An entry-only RC resumes here after full validation.
  One transaction saves a host-local `v3_integrity` record, changes the
  private write and rebase checks, and drops five duplicate indexes and the
  index for unfinished conversions. The migration rechecks state under lock.
  It locks the marker and index targets exclusively with writers stopped.
  A failed transaction leaves the entry and original indexes available for retry.
- [20261229035322](v2_9/20261229035322_demo_trial_expiry.sql) adds the
  host-local `demo_trials` queue and row guards. Stop writers and verify an
  offline backup before upgrading. The migration takes DDL locks on the
  guarded tables with a five-second lock timeout. It neither rewrites
  content nor enrolls existing teams. A lock failure rolls back this step.
  Retry with writers stopped. Check migration status, startup and authority
  before reopening. Down refuses to lose registrations. Restore the verified
  backup before reopening writes or repair forward afterward.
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
  interrupted startup, status and restart. Down cannot cross trial registration, integrity or entry.

The shared Go entry replaces `semantic_assessments_inherited_scope` on both
paths before publishing authority. The existing write fence covers this
trigger change. It rewrites no rows and leaves RLS and constraints in force.
A transfer staging the matching team and job keeps each assessment's source
space and generation, including a sealed archive. All other inserts inherit
the parent ingest's placement. The catalog check expects the original trigger
before entry and the corrected trigger thereafter. A rollback restores the
original definition on upgrade.

### Integrity and recovery

Ordinary startup validates the entire journal and catalog, including the
position of any separately approved retirement. Authority reads check the
origin, integrity record, retirement and current data in one repeatable
snapshot. Preserve historical reports and checkpoints for preflight, guarded
private migration, rehearsal, control retirement and recovery. Keep the
date-dependent partition checks and all existing migration files intact.

The integrity record binds stable local mapping and writer identities and
the original privacy and Topic counts and terminal keys. Generation changes,
purges and transfers still require valid current placement and ownership.
An upgraded host stores up to 1,000 local hold identities per protected
`v3_hold_page` record. This detects an omitted hold after growth without
freezing its release state. A fresh installation has no such historical
inventory. Imports still require the activated transfer and destination
fence. This proof cannot recover records lost before it was created.

### Historical regressions

The [v2.9.9 archive](https://github.com/markhuangai/dense-mem/tree/baeca4fab64388f9bd390ac4114de32bc4f68f51/migrations/postgres)
contains all 174 historical SQL files and their release guides. The
[archive helper](../../scripts/postgres-v2-archive.sh) checks the pinned
commit and the digest of the sorted paths and SHA-256 checksums. The
migration check compares the original files against that archive across
the transition. New deployments retain a single ordered history.

Historical tests extract a private temporary copy on first use and clean it
up on exit. A full clone with the commit works offline. In a shallow clone
or source export, the helper can fetch just the pinned revision from the
public upstream into temporary storage. To use an offline mirror, set
`DENSE_MEM_V2_ARCHIVE_REPO` to the absolute path of a local Git repository
containing that commit. An incomplete mirror or checksum mismatch stops the
test. The v3 server has no archive dependency.

The 21 conversion cases listed in [#1154](https://github.com/markhuangai/dense-mem/issues/1154)
belong to [v2.9.9](https://github.com/markhuangai/dense-mem/tree/baeca4fab64388f9bd390ac4114de32bc4f68f51).
Run the issue’s PostgreSQL command from that complete revision. The current
registry no longer selects those cases. Other historical tests still use the SQL archive.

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

## Disposable demo trials

Only the demo binary issues a trial. It records the team and deadline in
one transaction and issues a key with that deadline. Access expires after
24 hours. The worker checks up to 100 due teams at startup and every ten
minutes. It first revokes access through the normal team service. It then
locks and verifies the registration, tombstone, identity state, spaces,
holds and outstanding work. A failure leaves the trial inaccessible and
eligible for retry. Normal team deletion still retains history.

Use the protected console event `demo_trial_cleanup` to identify the team,
stage, reason, attempt and next action. A failed sweep reports
`demo_cleanup_sweep_failed` and the worker tries again. A `pending` row can
already be revoked. `held` waits for an authorized hold release. `failed`
retries after the reported delay. Check repeated failures and resolve the
reported database or privacy condition before expecting progress. There is
no fixed erasure deadline.

A `completed` row and its `ERASE` audit event commit together. **That commit
is irreversible.** The transaction removes recoverable private and shared
memory, session and source copies, search and Topic data, replay material,
database diagnostics, logs and keys. It keeps inactive identity and space
records, counts, hashed retries, scrubbed audit history and upgrade
identifiers. New failed sign-ins on the demo keep ban and audit events
without request snapshots. This process covers application database rows
only. The standard demo can send data to a live API and trace logs can
contain submitted text. The worker has no control over console output,
clients, backups or provider copies.

### Inventory before any historical enrollment

There is no automatic enrollment of pre-upgrade teams. Older active trials
with matching issuance audits, credential, owner and deadline can be revoked
by the worker. That action preserves their data. To review candidates on a
separately authorized installation, use a read-only operator session. Page
by the last team ID, starting with the nil UUID. This query intentionally
includes tombstones and ambiguous records. It never selects a team for
deletion.

```sql
BEGIN READ ONLY;
SET LOCAL app.tx_mode = 'system';
SET LOCAL statement_timeout = '5s';
SELECT t.id, t.status, t.deleted_at, t.metadata->>'demo_expires_at' AS advertised,
       (SELECT count(*) FROM credentials c WHERE c.team_id=t.id) AS keys,
       (SELECT max(expires_at) FROM credentials c WHERE c.team_id=t.id) AS last_expiry,
       (SELECT count(*) FROM audit_log a WHERE a.team_id=t.id AND a.operation='CREATE'
          AND a.actor_role='demo' AND a.correlation_id='demo-provision') AS issuance_events
FROM teams t
WHERE t.id > '00000000-0000-0000-0000-000000000000'
  AND NOT EXISTS (SELECT FROM demo_trials d WHERE d.team_id=t.id)
  AND (t.metadata @> '{"demo":true}' OR t.config @> '{"demo":true}' OR EXISTS (
    SELECT FROM audit_log a WHERE a.team_id=t.id AND a.actor_role='demo'
      AND a.correlation_id='demo-provision'))
ORDER BY t.id LIMIT 100;
COMMIT;
```

1. Match the original `profile` and `api_key` creation audits to the team
   and credential IDs, name, metadata, owning membership and exact database
   deadline. Compare timestamp strings only at the precision recorded by the
   old provisioner. Reject multiple owners, changed keys, missing proof,
   active access, outstanding transfers and any ambiguity. Never infer
   authority from a name, IP, correlation value or a demo flag alone.
2. Obtain separate approval for the exact expired team IDs and irreversible
   operation. Record the evidence and approval in the operator change record.
   Keep the worker stopped during enrollment. Recheck the single approved
   tombstone and all evidence under locks in a system transaction. Verify
   revocation, no holds, and no outstanding privacy or transfer copies.
3. For that ID only, insert a pending `demo_trials` row with `expires_at` and
   `next_check_at` both equal to the corroborated credential expiry, and
   append the authorization reference to the audit trail in the same
   transaction. Roll back any mismatch. Committing enables the ordinary
   worker to erase that trial on restart. Verify the saved disposition and
   receipt. Never bypass the worker's checks or truncate shared tables.
