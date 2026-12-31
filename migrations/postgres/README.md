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
listed scripts. All scripts in `v2_9` belong to v3. That directory remains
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
- `20261229031632` retires direct company tokens. Before stopping all
  instances, [settle team transfers](../../internal/transfer/README.md),
  check private Control `/control/api/oauth/status` and enabled providers
  for external authority, and verify a backup. Treat unreadable settings as
  potentially affected. Run the ordinary offline upgrade. Under system RLS
  and ordered locks (five-second wait), active external or unreadable
  settings expire pending requests and unused codes, revoke live key and
  SSO grant families and invalidate their tokens. Check protected installer
  logs for `postgres_v3_oauth_reconnect_required` and confirm commit.
  Disabled, retired or readable login-only settings alone preserve grants.
  Consent, audit and fenced released-source history remain. Exclusive locks
  on `sso_providers` and `team_transfer_identity_mappings` allow metadata-only
  removal of `protected_resource_config`, its check and index, and
  `incoming_membership`. No heap rewrite or cascading drop is needed.
  Irreversible after commit. Restore the verified backup only before reopening
  and reconcile peers. After reopening, repair forward. Verify discovery,
  reconnect affected clients with fresh least-privilege consent or a team key,
  and confirm old tokens fail. Company scopes never carry over.
- `20261229032116` retires Recall feedback. All serving processes require
  this step. Read the [clearance procedure](#recall-feedback-clearance)
  before starting an upgrade, including a restart with a newer image.
- `20261229180059` installs the [audit retention](../../adr/architecture.md#audit-retention)
  policy and trigger under a one-second lock timeout. No row rewrite or purge
  occurs during migration. Settle transfers and preserve needed audit history
  before upgrading. On **first server startup**, eligible events older than
  30 days can be deleted before an operator opens Control. The local Down
  step restores the preceding catalog only before the irreversible team
  deletion upgrade. It cannot restore deleted events. Restore only
  before reopening writes. Repair forward afterwards.
- `20261230121500` is the irreversible local deletion boundary. Stop writers
  and verify a restored backup. On the original version, complete or cancel
  transfers and finish privacy operations with local approval, either host's
  preparation, ongoing removal or a pending peer decision. Resolve unfinished
  transfer erasures targeting an archive or a missing space, including those
  on hold or awaiting approval. The installer rechecks under lock.
  Allow for exclusive locks on altered tables, associated
  indexes and log partitions, catalog scans and validation of Topic batches.
  Retiring holds drops live fields and adds a transaction-wide timestamp.
  No content backfill or sweep of previously deleted teams runs. Receipts
  remain under forced RLS. Audit expiry preserves the deletion proof on the
  team receipt without retaining the event payload. Existing private holds expire automatically,
  including imports. Queued erasure, retention and diagnostic expiry may run
  immediately on restart. Local transfer copy holds survive. Restore only
  before reopening writes. Repair forward after reopening.
  If the runtime role differs from the migration owner, reapply its existing
  `SELECT, INSERT, UPDATE, DELETE` grants after the upgrade and before starting
  the service. The seven new tables are `team_deletions`, `retired_memory_spaces`,
  `retired_team_memberships`, `retired_ownership_aliases`, `retained_team_records`,
  `detached_memory_links` and `migration_record_omissions`. Keep forced RLS in place.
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
  interrupted startup, status and restart. Down cannot cross Recall retirement,
  OAuth retirement, the integrity step or entry.

The shared Go entry replaces `semantic_assessments_inherited_scope` on both
paths before publishing authority. The existing write fence covers this
trigger change. It rewrites no rows and leaves RLS and constraints in force.
A transfer staging the matching team and job keeps each assessment's source
space and generation, including a sealed archive. All other inserts inherit
the parent ingest's placement. The catalog check expects the original trigger
before entry and the corrected trigger thereafter. A rollback restores the
original definition on upgrade.

### Private access upgrade

Stop all writers and verify the offline backup before upgrading. Resolve
unfinished transfers, directory provisioning and copy holds on deleted
teams on the previous build. Account for keys that currently write shared
memory on behalf of an ordinary member. Replace those integrations with
team-managed keys. Surviving keys keep their own notes. Confirmed departures and deleted teams follow the cleanup rules below.

- `20261230194714` prepares the access and removal inventory. A confirmed
  manager-issued job keeps its stored grants independently of its issuer.
  A missing or expired issuer cache never holds up the job. Ambiguous
  SSO-issued keys become personal. All existing keys start without SSO reads.
- `20261230194715` completes cleanup of previously deleted teams. A failed
  run resumes at the first unverified team. The installer checks receipts,
  local custody and content absence before reopening. Historical mapping
  retirements alone cannot prove a departure in a surviving team.
- `20261231121755` adds one SHA-256 checksum per deleted team. It covers
  the actual space IDs, owners, generations and archive flags, including
  empty spaces. A membership that never had a space requires no space record.
  For past deletions the upgrade can verify only the records that survive
  to this point. New deletions record the checksum before removing the
  spaces. Startup rejects a restore if the records disagree with the checksum.

The offline executor takes ordered exclusive locks with a five-second lock
wait. Allow time and WAL capacity for the grant and alias backfills, indexes,
and one atomic purge per affected team. Check installer logs for the exact
stage. Reapply the normal runtime grants to new relations before a restricted
runtime restart. These steps are irreversible. Restore only while stopped
and before any new writes. Otherwise repair forward and reconcile peer state.

## Recall feedback clearance

The upgrade permanently removes the contents of `recall_rerank_outcomes`,
`recall_outcomes` and `recall_feedback_events`, including eligible records
whose expiry date has not arrived. Each host drops its local tables in place.
The migration never copies, archives or forwards queries, ratings, comments,
result references or reranking payloads. Existing privacy receipts and copy
identifiers remain available for audit. The same transaction marks only the
retired records disposed, using each job's original section order. It removes
the collection and retention settings and withdraws `feedback:read`. Upgrade
clients that require `suggested_actions` first.

The installer checks clearance before upgrading and again before disposal.
If feedback retirement fails after the OAuth step commits, the issuer change
and revocations remain in effect. Resolve the blocker and resume from the
OAuth checkpoint.

1. Keep both transfer peers on compatible binaries. Complete erasures that
   affect feedback or its transferred copies. Finish transfers and dispose
   of staging fragments and validated rows, even for teams with no feedback.
   Section numbers change.
   Use a signed abort only before release. After release, recover forward.
2. Account for every affected space, generation, mapped owner, retained
   transfer copy, inactive source and backup on both hosts. Confirm disposal
   authority. This installer automatically retires private legal holds.
   They do not delay feedback disposal. Transfer copy holds still apply.
   Stop if any copy is held, missing from the inventory or unclear. A completed
   transfer or an unreachable peer cannot establish clearance. Check both
   installations before upgrading either one. The local installer checks the
   staging disposal receipts and local copy holds. It cannot inspect remote holds.
   Operators remain responsible for backup retention, erasure and any restored copies.
3. Verify an offline restore. Stop ingress, workers, other writers and DDL.
   Start the upgrade with the migration owner. The installer checks local
   clearance again under system RLS and ordered locks. It waits up to five
   seconds per lock and takes ACCESS EXCLUSIVE on the three tables and their
   space parent. Matching settings, grants and copy dispositions generate row updates and WAL.
   Child-first DROP RESTRICT performs no heap rewrite. A dependency blocks
   the transaction. Plan downtime for catalog verification and grant scans.
4. On refusal, read `postgres_v3_migration_failed` for the execution ID,
   version, checkpoint, stage, cause, transaction outcome and recovery action.
   Resolve the named condition before retrying. For uncertain commits verify
   the journal and catalog first. Resume the verified prefix. Restore the full
   backup only before reopening. After reopening, repair forward.

The installer retains historical ownership mappings and completed privacy
receipts. Existing directory policies keep the original scope counts used
to select overlapping groups, including inside encrypted transfers. The
retired value contributes no usable permission. Released sources stay fenced.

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

The deletion step retires active private holds automatically. Verify historical
IDs against protected receipts after live spaces and memberships disappear.
A detached reference must match its original team, row, column and target.
Original deletion receipts can include a historical sealed count. Preserve that
proof when purging all remaining local content, including mixed archives.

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

For committed intermediate states, integration tests build a test entry in
a private export of the same release. It calls the released Go methods on
a disposable database. The current installer then runs against that state.
This helper cannot reproduce failures injected on a particular connection.
Keep the in-process migrator for those tests, including interrupted recovery,
lock and notice checks, role changes and rollback probes. Identity cleanup
and interrupted Topic seeds in image tests also keep their existing setup
so the worker needs neither a Docker socket nor another module build.

Run the conversion checks in [#1154](https://github.com/markhuangai/dense-mem/issues/1154)
and [#1188](https://github.com/markhuangai/dense-mem/issues/1188) from a complete
checkout of the pinned release. Each issue records its own selection. This
example replays the old system profile name collision on disposable PostgreSQL.

```bash
test "$(git rev-parse HEAD)" = baeca4fab64388f9bd390ac4114de32bc4f68f51 || exit 1
id=postgres/TestOverdueConflictResolutionMigrationAvoidsLegacySystemProfileNameCollision
env -i HOME="$HOME" PATH="$PATH" DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 \
  DENSE_MEM_REQUIRE_POSTGRES_TESTS=1 go -C cmd/e2e run . --phase precheck \
  --case "$id" --timeout 45m --total-timeout 120m
```

Keep tests of current behavior on both v3 origins. Some still need the archive
to seed an intermediate state, such as control retirement before the feature
snapshot or private copies under a transfer copy hold. The [test guide](../../scripts/README.md#historical-postgresql-tests)
explains how to check the selection and replay the SQL assertions.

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
