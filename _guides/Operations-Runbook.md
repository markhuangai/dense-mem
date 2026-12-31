---
title: "Operations Runbook"
permalink: "/Operations-Runbook/"
legacy_source: "Operations-Runbook.md"
workflows: ["diagnose","storage","privacy"]
---

# Operations Runbook

Establish the deployed image, effective configuration, database state, and operation IDs before acting. Source documentation does not establish which binary is deployed.

## Kubernetes maintenance

Follow the [pod replacement procedure]({{ '/Cloud-Deployment-References/#replace-a-pod' | relative_url }}) for one unchanged replica. Use the [offline procedure]({{ '/Cloud-Deployment-References/#change-configuration-or-version' | relative_url }}) for version changes. Stop all writers and verify a restored backup before migrations. Use [restore and incidents]({{ '/Cloud-Deployment-References/#restore-and-incidents' | relative_url }}) for managed stores, certificate renewal and credential rotation.

## Startup And Readiness

Before starting a build with audit retention, read [Audit retention upgrade](#audit-retention-upgrade).

The control portal exchanges the operator token for an HttpOnly browser session. A browser using a stored token from an older version must sign in again. The cookie follows the access protocol, supporting both HTTP and HTTPS; protect private HTTP traffic with the deployment's network controls. Sign-out revokes the individual session, and rotating the configured operator token invalidates sessions after each instance adopts the new token. Direct control API token headers remain supported.

This session behavior is introduced by [application revision 422d9567](https://github.com/markhuangai/dense-mem/commit/422d956707fc32569a7c9c71bf7d454baf9b1b68) and takes effect when a build containing that revision is deployed.

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Config["Validate configuration"] --> Primary["Connect writable PostgreSQL primary"]
  Primary --> Check["Check installer and database state"]
  Check --> Lock["Acquire migration lock and recheck"]
  Lock --> Migrate["Apply pending ordered migrations"]
  Migrate --> Search["Verify embedding and index contracts"]
  Search --> Compose["Attach required sinks, listeners and workers"]
  Compose --> Ready["Ready for traffic"]
```

| Dependency | Role |
| --- | --- |
| PostgreSQL + pgvector | Required durable authority and search execution. |
| Assessment and embedding providers | Required configured clients; affected operations surface failures. |
| Redis | Required shared coordination for multiple instances; single-process local mode is supported. |
| Operation-log sink | Required PostgreSQL diagnostic sink participates in readiness. |
| Prometheus/OTLP | Optional telemetry according to configuration. |

```bash
docker compose ps
docker compose logs --tail=100 server
curl -fsS http://127.0.0.1:8080/health
curl -fsS http://127.0.0.1:8080/ready
```

Migrations have no overall deadline by default (`postgres.migration_timeout_seconds` set to `0`); shutdown still cancels. Structured phase/count observations and liveness heartbeats are described in [Telemetry]({{ '/Telemetry/#migration-observations' | relative_url }}). Extend startup/healthcheck grace and rollout deadlines for a long migration instead of launching a competing migration process. See [Configuration]({{ '/Configuration/#postgresql-and-pgvector' | relative_url }}).

Before the public URL migration, verify a restore-tested backup and inspect both legacy settings on the old release. A conflict or invalid URL stops migration before the listener opens. The repair and recovery sequence is in the [base path upgrade check]({{ '/Configuration/#base-path-upgrade-check' | relative_url }}).

### V3 Database Entry

**Check the target image before stopping any services.** These steps cover
the [v3 installer](https://github.com/markhuangai/dense-mem/pull/1178)
with `20261231135819_retire_team_transfer.sql` in its
`migrations/postgres/v3.sha256` manifest. If that entry is missing, use
the migration guide shipped with the target release. Older installers can
require both hosts to resolve outstanding transfers and erasures first.

A `v2.9.10-rc.N` tag alone cannot tell you which installer it contains. The release owner will rehearse the final containing candidate by digest and promote those same images directly to `v3.0.0`. Image labels and the server's build version retain the original RC identity. There is no planned stable `v2.9.10`. The MCP contract remains `dense-mem.v2.8.0`.

~~~mermaid
flowchart TB
  Source{"Database state"} -->|Empty| Create["Create the schema and defaults"]
  Source -->|Earlier| Convert["Complete the pinned v2 route"]
  Convert --> Checkpoint["Verify the v2.9.9 checkpoint"]
  Source -->|Completed v2| Checkpoint
  Checkpoint --> Entry["Record the transition in place"]
  Create --> Validate["Validate v3 authority and data"]
  Entry --> Validate
  Source -->|Verified v3 prefix| Resume["Apply pending versions in order"]
  Resume --> Validate
  Source -->|Unknown or inconsistent| Stop["Keep ingress closed and inspect"]
~~~

**Review queued erasures and retention dates before upgrading.** Migration
`20261230121500` retires private legal holds, including imported holds.
An installer containing `20261231135819` also retires transfer copy holds.
Workers can erase previously protected data as soon as they restart. Check
[what happens to existing teams](#transfer-a-team-between-installations)
and preserve any required audit history before the maintenance window.

If the application runs under a separate database role, have the migration
owner reapply its existing table grants after the upgrade and before restarting
the application. Grants on existing tables do not extend to new tables.
Replace `app_role` with the existing runtime role and keep forced row-level
security enabled.

~~~sql
GRANT SELECT, INSERT, UPDATE, DELETE ON
  public.team_deletions, public.retired_memory_spaces,
  public.retired_team_memberships, public.retired_ownership_aliases,
  public.retained_team_records, public.detached_memory_links,
  public.migration_record_omissions
TO app_role;
~~~

After migration, also grant the separate runtime role read access to the
two history tables before restarting the application.

~~~sql
GRANT SELECT ON public.historical_team_origins, public.historical_audit_events
TO app_role;
~~~

1. Close ingress, drain requests and stop every service, worker and schema writer. Keep older binaries stopped throughout the transition. Record image digests, database versions, team and owner counts, Evidence and provenance fingerprints, receipts, audit history, legal holds and sealed erasures. Restore the [backup](#backup) in isolation and verify the recorded state before proceeding. Repeat the backup and restore check at each irreversible boundary.
2. For an earlier installation, finish the applicable stages below in order. Pin each server as `ghcr.io/markhuangai/dense-mem@sha256:<digest>`. Retain the linked source, its ordered SQL, Go executors, tests and recovery instructions with each backup.
3. Start one installer against the writable PostgreSQL primary with the application table owner and the unshadowed `public` schema. Keep other processes and DDL stopped. A matching pre-change RC database qualifies by its complete schema, history and receipts. A matching version number alone is insufficient. Never edit Goose rows, create a receipt by hand or start an older image against a database that has crossed the boundary. If you use separate roles, finish pending migrations as the owner before restarting the restricted application login. Preserve its table and sequence privileges and the [operation-log maintenance grants](#operation-log-partition-upgrade).
4. Check the [schema and authority requirements]({{ '/PostgreSQL-Cluster-Safe-Schema/#migrations-and-proof' | relative_url }}). Compare the recorded fingerprints and verify private and team visibility, replay, Trace, Recall, historical receipts and the expected local team states. Cold-start the same image, check readiness and confirm there is no pending migration before reopening traffic.

| If starting from | Pinned source and stage | Linux amd64 image digest |
| --- | --- | --- |
| Legacy v1 | Use the [v2.1.2 guided conversion](https://github.com/markhuangai/dense-mem/tree/9c155642b31fd6ceaeb6a8c83172b93bfcbdbac4). Preserve the source graph offline, verify the restored copy and complete preflight and cutover. | `e209c2d1781501f3141711c01c2bdf1b59f22e43cc3b1f2f67cc1e2a3e41031f` |
| A database below the Evidence-only cutover | Run [released v2.8.0](https://github.com/markhuangai/dense-mem/tree/cf3b1f73cfc1db0d2733f63727d9a1da7284072f) through `20261110010000`. See [destructive migration boundary](#destructive-migration-boundary). | `7ece62ca19b44eebe888ad6a2505238ac03df1e2a55871c133e8fba73effeabf` |
| Completed v2.8.0 or later supported v2 | Finish any interrupted private or Topic conversion with its matching installer, then run [v2.9.9](https://github.com/markhuangai/dense-mem/tree/baeca4fab64388f9bd390ac4114de32bc4f68f51) through `20261223120001`. Verify its receipts and restore-tested backup. | `4b7f78b3907edba340b86f0e9580049dac0462dafa6f006dbd2cfb5695c7497f` |

Keep the [v2.9.9 SQL archive and release guides](https://github.com/markhuangai/dense-mem/tree/baeca4fab64388f9bd390ac4114de32bc4f68f51/migrations/postgres) with the pinned installer and restore-tested backup. The archive holds all 174 historical scripts. Before the maintenance window, run `bash scripts/verify-v3-installer.sh archive` from the source revision containing #1153. This rehearses the upgrade and compares the SQL checksums with the pinned images. A v3 server never fetches these files. Preserve existing Goose records and completion receipts.

If this installation originally ran v0.1.0 or v0.1.1, its seven original Goose rows can precede the full v2.9.9 history. Preserve them through the upgrade. They do not replace any later migration.

#### V3 integrity migration

The [integrity step]({{ '/PostgreSQL-Cluster-Safe-Schema/#migrations-and-proof' | relative_url }}) follows entry on `main`. Check the image digest and its `migrations/postgres/v3.sha256` for `20261228010000_v3_integrity.sql`. For images also containing `20261229031632_retire_external_mcp_oauth.sql`, follow the [MCP reconnect procedure](#mcp-oauth-connections) before stopping the service.


The operator must stop all instances, workers and schema changes, verify a
restorable backup, and run one installer on the writable primary. A database
that already completed v3 entry resumes at the integrity migration. If the
step fails, keep traffic closed. Verify the last committed step and retry
with the same complete image after correcting the cause. Confirm the integrity
record and journal entry on cold restart before reopening. Never use an older
image to reverse the step. Restore a verified backup only before reopening
writes. Afterward, repair forward.

#### If Startup Stops

Keep traffic closed. In protected logs, locate `postgres_v3_migration_failed` and use `migration_execution_id` to follow the stage, version, last verified checkpoint, object, cause, transaction outcome and recovery action. Database details can be omitted to protect user data. For a checksum failure, recover the complete image by digest. For a lock or fence failure, identify the competing process and check for unexpected DDL before retrying. A verified empty database, an otherwise empty database with only the initial Goose zero row, a complete checkpoint or a verified committed v3 prefix can resume with the same installer.

If startup reports inconsistent private migration records, check local ownership mappings, sealed assessment placements and the last committed migration. After `20261231135819`, verify the [local history record]({{ '/PostgreSQL-Cluster-Safe-Schema/#migrations-and-proof' | relative_url }}) against the protected history tables. Keep the installation offline until the records agree. Never recreate a missing receipt by hand.

If the outcome is uncertain, check committed history and authority before retrying. Restore the verified stopped-writer backup only while writes remain closed. Once writes resume, repair forward to preserve newly accepted data. The separate `migration-control-retirement` command remains an irreversible maintenance operation. Use it only with its own operator approvals, five recorded gates, matching row counts, dependency checks and a rehearsed restore. A v3 upgrade never requires retirement.

### Destructive Migration Boundary

For an installer containing `20261231135819`, complete the [Recall feedback clearance checklist](https://github.com/markhuangai/dense-mem/blob/main/migrations/postgres/README.md#recall-feedback-clearance) on this installation. For an earlier installer, follow its release guide before starting either host’s upgrade.

Migration `20261229032116` permanently removes eligible feedback, including unexpired records. Finish unrelated pending erasures that affect feedback. With `20261231135819`, a sealed local erasure waiting for a former peer can continue locally. If feedback removal fails after the OAuth step commits, the issuer change and revocations remain in effect. Resolve the reported cause and resume from the verified checkpoint.

For a database that still needs the Evidence-only cutover, use the released v2.8.0 upgrade procedure. Stop its application services and verify a matching restore-tested backup. Migration `20261110010000` removes retired graph data and resets derived organization in one transaction with inventory, hold, dependency, and retained-Evidence checks. A blocked check stops the upgrade; inspect the bounded failure before proceeding.

Before destructive commit, transaction rollback preserves the prior state. After commit, restoration requires the matching backup; after new accepted writes, use forward recovery unless separately authorized. Ordinary rolling changes must remain compatible with the previous supported binary.

For legacy attribution diagnostics and migration, use the commands and procedure shipped with released v2.8.0. Continue from that release through the [v2.9.9 checkpoint](#v3-database-entry) before v3 startup.

### Operation-Log Partition Upgrade

For an image containing the operation-log maintenance change, stop all application services and verify an offline backup by restoring it in isolation. The old relation stays on disk until the copy has been reconciled and the swap commits. Leave room for the retained copy with its indexes, temporary work, and WAL. [Application PR #983](https://github.com/markhuangai/dense-mem/pull/983)

Follow `operation_log_partition_migration_started`, `operation_log_partition_migration_progress`, and `operation_log_partition_migration_completed` in private stdout using their `migration_execution_id`. Compare `legacy_bytes`, `retained_bytes`, and `reclaimed_bytes`. If a restart finds the swap already committed, it measures retained storage again and reports the unavailable historical sizes as null. The migration copies the newest rows within retention and budget. It can keep a current-day batch that crosses the threshold and reports that overage. The committed swap drops the old heap and returns its relation space to PostgreSQL's volume.

If the migration owner and application login are separate PostgreSQL roles, grant `EXECUTE` on `public.dense_mem_maintain_operation_log_partitions(integer, bigint, integer, integer)` and `public.dense_mem_measure_operation_log_storage()` to the application's maintenance role after the offline migration and before restarting the service. A role that only appends operation logs needs its existing table privileges.

If the copy stops, keep writers offline and resume using the same compatible image. When reconciliation fails, investigate the reported phase and keep the source fenced. Recovery after the swap requires the verified backup before reopening writes or a forward repair afterward.

### Evidence-Only Cutover

~~~mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Backup["Stop incompatible readers/writers<br/>Verify restore-tested backup"] --> Pending{"Migration 20261110010000<br/>pending?"}
  Pending -->|"Yes"| Migrate["Apply atomic cutover<br/>Reset derived organization"]
  Pending -->|"No"| Skip["Skip reset<br/>Keep current organization"]
  Migrate --> Receipt{"Committed receipt<br/>verified?"}
  Skip --> Receipt
  Receipt -->|"No"| Stop["Stop and inspect<br/>transaction outcome"]
  Receipt -->|"Yes"| Start["Start compatible application"]
  Start --> Enabled{"Maintenance enabled<br/>and unpaused?"}
  Enabled -->|"No"| Wait["Wait for enable / resume"]
  Enabled -->|"Yes"| Rebuild["Rediscover eligible shared Evidence<br/>Rebuild within model capacity"]
  Wait -. "Enable / resume" .-> Rebuild
~~~

[Topics And Organization]({{ '/Topics-And-Organization/#evidence-only-cutover' | relative_url }}) defines the retained and reset state. The rebuild uses existing eligible Evidence without resubmission. It runs after startup under the saved maintenance settings and can produce different topics, IDs, and assignments. Migration completion does not establish rebuild completion.

Inspect the transaction outcome and retained receipt using [migration observations]({{ '/Telemetry/#migration-observations' | relative_url }}). After a committed destructive cutover, recovery of the previous organization requires the matching backup and the restore procedure below.

## Staging Deployment

~~~mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Select["Authorize image tag<br/>Resolve exact source revision"] --> Pin["Verify production variant<br/>Pin immutable image digest"]
  Pin --> Restore["Stop staging application<br/>Restore production copy"]
  Restore --> Migrate["Run migrations using<br/>the pinned application image"]
  Migrate -->|"Success"| Verify{"Read-only state, catalog,<br/>and Evidence checks pass?"}
  Verify -->|"Yes"| Start["Start the same pinned image<br/>Wait for health and readiness"]
  Verify -->|"No"| Stop["Leave application stopped<br/>Inspect failure and receipt"]
  Migrate -->|"Failure"| Stop
~~~

Install the host staging bundle (`setup-rehearsal-dir.sh`, `refresh-base.sh`, `rehearsal-db.sh`, `sync.sh`, `deploy-staging-copy.sh`, and the updated `pgvector-stage` Compose file) beside the staging Compose directory before dispatching **Deploy staging** or relying on ephemeral physical rehearsals. Source updates in the repository take effect on the staging host only after those host files are installed and the updated `pgvector-stage` mount is active. On `main` (since `fcefe8446661`), configure the staging server image in host Compose as `${DENSE_MEM_IMAGE_REPOSITORY:-ghcr.io/markhuangai/dense-mem}:${DENSE_MEM_IMAGE:?image required}`: release and prerelease tags stay on `dense-mem`, while `test-<PR>` preview tags export `DENSE_MEM_IMAGE_REPOSITORY=ghcr.io/markhuangai/dense-mem-preview` and fail closed if Compose does not honor it.

- **Physical base storage (`pg-pool/`)**: `setup-rehearsal-dir.sh` creates plain `ext4` directories under `dense-mem-stage/pg-pool/{base,clones,stage}` (`999:999`) with zero fixed disk preallocation, plus host-only `dense-mem-stage/state/` (`0700`, never mounted into containers) for lock files and `0600` staging SCRAM/HBA fallbacks.
- **Nightly sanitized base (`refresh-base.sh`)**: Captures a throttled `pg_basebackup` from production `pgvector` without altering production configuration, then runs one offline `--network none` container to strip production TLS keys, recovery signals, `postgresql.auto.conf`, and `pg_ident.conf`, exclude the unrelated trial database from the offline copy, close copied Topic maintenance work, scrub every password in `pg_authid`, verify a clean shutdown, and atomically publish `pg-pool/base/current` with `mv -T --exchange`. Schedule only `refresh-base.sh --scheduled` under `state/rehearsal.lock` in the nightly cron job.
- **Ephemeral CI rehearsals (`rehearsal-db.sh`)**: Copies `base/current/pgdata` with `ionice -c 2 -n 7 cp -a --reflink=auto` into an isolated ephemeral PostgreSQL 18 container on loopback `127.0.0.1:15434` (`--memory=2g --cpus=2 --shm-size=512m`), sets a per-run random SCRAM-SHA-256 password on `denseMemService` (leaving `mark` passwordless), validates `pg_hba.conf` before reloading and probing `127.0.0.1:15434`, and removes both container and clone on exit. CI rehearsals receive no `PGVECTOR_STAGE_DSN` secret and leave persistent `pgvector-stage` (`15433`) running and untouched.
- **Persistent staging refresh (`sync.sh` and `deploy-staging-copy.sh`)**: `deploy-staging-copy.sh` runs through the protected `staging-migration` environment, acquires `state/stage.lock`, and invokes `sync.sh` (45-minute budget for cold-base refreshes). `sync.sh` preserves `pgvector-stage`'s SCRAM hashes and `pg_hba.conf` (falling back to the validated `0600` copies in `state/` if `pgvector-stage` is stopped), prepares a fresh physical copy offline, stops `pgvector-stage` (`shared_buffers=512MB`, mounted at `/var/lib/postgresql` with `PGDATA=/var/lib/postgresql/pgdata`), atomically exchanges `stage/pgdata`, verifies readiness, and clears old storage only after recovery succeeds.

Validation checks migration state, catalog compatibility, and Evidence preservation. A copy for the v3 installer must meet the [v3 database entry requirements](#v3-database-entry). Validate retained attribution with its recorded fingerprints. A failed migration or deployment does not restart an older fallback image.

After the cited application change merges to `main`, automatic prerelease publication performs a source-based ephemeral rehearsal, full validation of the release-stamped production candidate and package verification before publishing the tested artifacts. It creates the public GitHub prerelease after required publication readbacks. The rehearsal does not stop or start the staging application. The [deployment workflow](https://github.com/markhuangai/dense-mem/blob/main/.github/workflows/deploy-stage.yml) owns invocation and image selection; [Development And Testing]({{ '/Development-And-Testing/#staging-validation' | relative_url }}) describes the verification boundaries and pre-merge dispatch authorization rules.

Source availability does not establish live workflow rollout or deployed images. Verify the merged workflow runs before relying on this behavior. Failed automatic attempts remain in the next successful prerelease changelog. A tag or published image alone does not prove completion. Consult the [application change](https://github.com/markhuangai/dense-mem/tree/70a4020403d98e40d82ef7da651df4dcfc69639e) and verify the final publication job and exact source before recovery.

Use the workflow guide to rebuild a production image from an existing prerelease tag or to run manual preview-package cleanup. [Publish a prerelease image](https://github.com/markhuangai/dense-mem/blob/main/.github/workflows/README.md#publish-a-prerelease-image) · [Clean PR preview images](https://github.com/markhuangai/dense-mem/blob/main/.github/workflows/README.md#clean-pr-preview-images)

## Health Triage

1. Record the image/source revision, UTC window, correlation ID, and bounded public error.
2. Check readiness, database connectivity/locks, effective configuration, and required sink health.
3. Open the matching control diagnostic view and inspect actual capture availability.
4. Follow typed remediation; preserve source data and operation identity.

Console logs can contain admitted user text. Inspect within the operator boundary; collect only the authorized protected evidence needed for diagnosis.

## Synchronous Remember Failure Triage

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Call["Remember call"] --> Receipt{"Terminal receipt received?"}
  Receipt -->|"Yes"| Inspect["Inspect processing state,<br/>Evidence outcomes, errors and warnings"]
  Receipt -->|"No"| Unknown["Unknown delivery outcome<br/>Retain complete original request/key"]
  Inspect --> Error{"Failure class"}
  Error -->|"Input / policy"| Correct["Follow bounded correction guidance"]
  Error -->|"Provider / database"| Diagnose["Join invocation and canonical attempt"]
  Unknown --> Recover["Unchanged-request recovery when permitted"]
  Diagnose --> Recover
```

The control Remember view links admitted invocations to canonical attempts. Execution, replay, and key-conflict calls are different invocations and can refer to one attempt. Inspect phase, request hash, validation details, retry eligibility, and provider-exchange availability.

| Failure | Operator action |
| --- | --- |
| Initial security rejection | Use content-free rule/span metadata; no rejected body was captured. |
| Changed request under the same key | Compare saved request identity; do not bypass conflict by rotating keys. |
| Stale source or generation | Refresh authorized current state before an intentional revised operation. |
| Provider/embedding failure | Check actual endpoint/model, remaining deadline, dimensions, and returned retry action. |
| Commit failure | Check transaction/fence errors and database health. |
| Retired contract | Inspect retained outcome; no replay through the removed graph contract. |

Staged exact intake can remain after required failure without new accepted semantic memory. A response-write observation is not proof of client delivery. See [Memory Write Pipeline]({{ '/Write-Pipeline/' | relative_url }}) and [Telemetry]({{ '/Telemetry/#operation-logs-and-protected-captures' | relative_url }}).

## Search Convergence

Inspect `GET /control/api/search/convergence` or the control Search convergence view. Compare expected, current, drifted, pending, and failed documents with active source/embedding/index generations.

Required foreground embeddings finish before Remember success. Later source or contract changes can need bounded reconciliation. Investigate the allowlisted failure and latest reconciliation outcome; do not repair search by rewriting canonical Evidence or relabeling incompatible vectors.

## Recall Latency Or Quality

| Observation | Investigate |
| --- | --- |
| Empty/degraded results | Public search states and degradations, then authorized source/lifecycle visibility. |
| Missing topic follow-up | Organization enablement, current memberships, dependencies, and unseen eligible counts. |
| Slow provider phase | Model, request/context size, concurrency, and provider diagnostics. |
| Slow database phase | Scoped full-text/vector plans, active index definition, connection pressure, and slow-query logs. |
| Quality changed | Compare remote live evaluation results with matched inputs under the [manual evaluation procedure]({{ '/Evaluation/#change-gate-and-artifacts' | relative_url }}). |

Use trace for individual Evidence state. Metrics cannot establish the lifecycle or truth of a source.

<span id="ontology-maintenance"></span>

## Topic Maintenance

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart LR
  Status["Inspect status"] --> Configure["Configure maintenance"]
  Configure --> Enable["Enable"]
  Enable --> Progress["Observe progress"]
  Progress --> Pause["Pause admission"]
  Pause --> Resume["Resume"]
```

| Private control route | Purpose |
| --- | --- |
| `GET/PATCH /control/api/config/topic-maintenance` | Read/update supported settings. |
| `GET /control/api/topic-maintenance/status` | Current policy, pause state, usage, and progress. |
| `GET /control/api/topic-maintenance/work` | Pending work, current failures and waiting merges. Optional filters are `stage`, `state`, `run`, `offset` and `limit` (1–50). |
| `GET /control/api/topic-maintenance/runs` | Bounded run history. |
| `POST /control/api/topic-maintenance/runs` | Explicit bounded run with retained `operation_key` and optional `max_batches`. |
| `POST /control/api/topic-maintenance/runs/{runId}/retry` | Supported explicit retry of the selected run. |
| `POST /control/api/teams/{teamId}/topic-maintenance/reassess` | Reassess 1–20 distinct, eligible, uncategorized shared Evidence IDs for this team. |
| `POST /control/api/topic-maintenance/pause` or `/resume` | Idempotent admission control with retained operation key. |

The reassessment body contains `operation_key` and `evidence_ids`. The server resolves the team's current shared-space generation. An invalid, private, or out-of-team target rejects the whole request. Replaying the same operation key and input returns the first run; changing the input under that key conflicts. The action is audited. Ordinary run retry selects failed work from the selected run.

### Investigate unresolved work

Check your deployed revision for the incremental maintenance update.

The private control endpoint `GET /control/api/topic-maintenance/work` accepts optional `stage` (assignment, topic_embedding, consolidation, community or equivalence), `state` (pending, failed, ambiguous, waiting or blocked), `run` (UUID), `limit` (1–50) and `offset` (0–1,000,000). Blocked includes failed and waiting items. Pending work can still need a vector or an open window. Use `more` to page through results. Counts and pages can change between requests.

In **Memory housekeeping**, open a failure count to see the current IDs, last known reason and suggested remedy. The list includes individual rejections in completed batches. Expired captures leave gaps. A missing vector by itself cannot show whether a request was sent.

For assignment and Evidence equivalence, the count and filter follow the stored outcome. For example, while a failed assignment retries, open **Failed** or request `?stage=assignment&state=failed`. The same item appears under `blocked` and stays out of `pending`. Its row shows **In progress** (`state=active`, `stored_state=failed`, `blocker=active_batch`). The run filter now matches the retry’s `run_id`. Use its `batch_id` and `dispatch` to distinguish a claim awaiting dispatch from an attempted call. The row offers no second retry. A successful publication removes the failure. A new failure belongs to the retry run. A claimed pending source likewise remains under **Pending** until its outcome changes.

| Stage | Automatic recovery for a new temporary provider failure |
| --- | --- |
| Assignment and Evidence equivalence | Explicit failed-run retry only |
| Topic vectors and consolidation | Wait one minute, then four minutes |
| Community placement | Wait one day before each of two retries |

These waits start after the provider finishes its internal attempts. A provider delay or a closed window can extend them. Three assessments include the initial assessment. Unknown and permanent failures stop immediately. For a blocked merge, resolve its failed assignment first. Uncategorized Evidence remains searchable and requires a separate reassessment only if you want a new classification.

Known failures from before upgrade stay stopped. Check protected diagnostics and correct the cause before selecting **Retry failed Topic work**. Start with one batch. A retry can incur provider charges and covers eligible failures from the selected run across stages. If a vector usage write fails after the provider responds, the exchange may already be billable. Check the batch and provider records before retrying. The accounting failure itself stops automatic resends.

### Recover a placement without a local run

Suppose **Seedlings** stays under **Garden** after a placement under **Orchard** fails. A live hierarchy conflict can record Orchard and its ancestry. An older record may identify only Seedlings and its installed parent, with no local run or rejected path to retry.

1. Open **Failed Topic placement** and locate the child. If neither a local run nor a rejected parent is shown, there is no run to retry. Garden tells you where the child is today. Editing Orchard or its ancestors alone cannot clear this hold.
2. Ask a team manager to review the child and its current parent in **Topics**. If the catalog is correct, leave the hold in place. Avoid cosmetic edits to force another attempt. A parent edit can affect other children.
3. If a definition is wrong, use **Save** to correct the child or the installed parent. For a child without a parent, correct the child itself. A material change invalidates the old hold. Check pending placement and the next admitted batch. Normal eligibility, window and capacity rules still apply, and a new provider call can incur charges.

For a reported Decision input overrun, compare the estimate, reported usage and effective limit in **Model decisions**. HTTP 200 can still fail complete-task validation. A sibling exchange may have stayed within the limit.

**Recorded model usage** is cumulative. Compare two **Current window** snapshots in the same window and correlate stage, run, batch and source versions with provider admissions. A scan alone cannot establish repeated model use. Missing usage cannot establish zero cost.

Inspect Topic assignment, Community placement, and Evidence-equivalence counts, failed or ambiguous outcomes, and unreconciled or unavailable usage. One-member automatic Topics do not block Community coverage. Filter structured logs by team, run, and batch to inspect candidate degradation, provider failures, stale inputs, and retry outcomes; protected payload chunks carry indexes and hashes for reconstruction. Pause stops background admission and lets dispatched work finish. Foreground assignment and Topic reads continue while enabled and paused. Disabling organization defers assignments and Topic reads. Ordinary Recall remains available.

See [Configuration]({{ '/Configuration/#topic-maintenance' | relative_url }}) and [Topics And Organization]({{ '/Topics-And-Organization/' | relative_url }}).

## Topic Storage Upgrade

This is the v2 stage of the [offline upgrade](#v3-database-entry). Use the pinned v2.9.9 installer to finish the relational Topics cutover and its later hybrid Topic migrations. See `20261125010002_relational_topics_cutover.sql` in the [v2.9.9 archive](https://github.com/markhuangai/dense-mem/tree/baeca4fab64388f9bd390ac4114de32bc4f68f51/migrations/postgres/v2_8).

1. Check the database version and source image. The v2.9.9 installer supports v2.8.0 through the final v2 checkpoint, including interrupted migrations within that range. For a database below the floor, use the released v2.8.0 upgrade procedure first.
2. Close application ingress, pause the old worker, and drain active requests. Stop every application service and confirm that writers have disconnected. With a server image that includes migration `20261127010000`, startup discards stale in-flight Topic maintenance batches and releases maintenance leases before applying pending migrations. It records orphaned provider attempts as unavailable usage and retains their attempt history. See `20261127010000_cleanup_inflight_topic_maintenance.sql` in the [v2.9.9 archive](https://github.com/markhuangai/dense-mem/tree/baeca4fab64388f9bd390ac4114de32bc4f68f51/migrations/postgres/v2_8).
3. Verify a PostgreSQL backup by restoring it in isolation. Record the source version, scoped counts, canonical fingerprints, legal holds, and historical receipts.
4. Start one compatible server with ingress held. Follow the protected stdout migration events for the version, phase, batch, row count, fingerprint, and outcome. The database fences writes until the migration reconciles the copy. Startup validates the completed migration before opening listeners.
5. Check Topic history, direct Recall, and retained settings before reopening traffic. After interruption, resume with the same version and check the new receipts. Use the verified backup for recovery before reopening writes and forward repair afterward.

After stopping the services in step 2, use a separate PostgreSQL operator session to identify any remaining application connections.

```sql
SELECT pid, usename, application_name, state
FROM pg_stat_activity
WHERE datname = current_database()
  AND backend_type = 'client backend'
  AND pid <> pg_backend_pid();
```

## Evidence Conflicts

Use the control Evidence-conflict workspace. Inspect exact positions and provenance before a version-fenced resolve/dismiss command. The current procedure and routes are in [Conflicts And Corrections]({{ '/Conflicts-And-Corrections/#operator-inspection-and-decision' | relative_url }}).

## Local team deletion

Local team deletion arrived in `20261230121500`. The procedure below assumes
the installation has also applied `20261231135819`. On earlier builds, use
the release guide to check transfer restrictions before deleting a team.

Follow [Deleting a team]({{ '/Portals-And-API-Keys/#deleting-a-team' | relative_url }}).
Check the installation before confirming. Deletion is permanent and local.
Remove active directory provisioning first. Check for copies on other
installations separately.

A positive `retained_sealed_records` count means that many sealed records
contain verified SSO notes inseparable from key content. Review the count
in the deletion audit. The records remain inaccessible. Unverified legacy
content is erased. A separate `coordination_cleanup_failed` warning can
appear alongside the count.

When deletion removes a key's private space, it also completes queued or
processing erasures for that space in the same transaction.

A conflict leaves the team unchanged. Use the correlation ID to find
`team_deletion` in protected logs and follow the recorded reason and next
action. Success confirms the database transaction and audit. A cache warning
requires checking cache cleanup. If the response is lost, check the team
and audit before retrying. A repeated delete returns `404`.

## Private-Memory Erasure

Check the operation ID, owner, private space and generation on this installation. A queued request only confirms acceptance. Wait for `completed` before reporting a verified local purge. If the operation fails, inspect the recorded reason. Never unseal the space or reset its generation to retry a stale write.

Erasure includes raw intake, extraction checkpoints, retained memory, dependent projections, and applicable migration copies. Unaffected spaces remain separate. Owner-facing requests and polling are in [Portals And API Keys]({{ '/Portals-And-API-Keys/#private-memory-erasure' | relative_url }}).

## MCP OAuth Connections

### Upgrading from direct company tokens

The original OAuth controls shipped in v2.9.2. Migration `20261229031632` retires direct company tokens. Use these reconnect steps when the target image also includes `20261231135819`. For earlier images, follow the release’s upgrade guide. See [implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }}).

1. Before downtime check private `GET /control/api/oauth/status` and `GET /control/api/sso/providers` for external authority or enabled MCP token validation. Count unreadable settings as potentially affected. Identify clients with their owners. Hidden grants can exist even if the UI lists none.
2. Verify a restorable backup and stop all instances and workers on this installation. Run the normal installer once. There is no extra opt-in.
3. Check protected logs for `postgres_v3_oauth_reconnect_required` and correlate by `migration_execution_id` with successful completion. Enabled external settings, including mixed, invalid or unreadable active configurations, invalidate pending requests, unused codes and live grant families for both sign-in methods across the installation. This prevents dormant grants from becoming usable. Disabled, retired or readable login-only providers alone preserve grants. Audit records, prior consent and archived team history remain.
4. Confirm the new journal entry and cold restart. Verify discovery advertises the Dense-Mem base and direct company tokens fail with `401`. Reconnect affected clients through [browser consent]({{ '/MCP-Clients/#browser-sign-in' | relative_url }}) or a team key. Check the exact URL, selected team and minimum grants. No tokens or scopes are converted.
5. On failure keep traffic closed and verify the committed journal before retrying. After commit, restore a verified backup only before reopening writes. Otherwise repair forward.

```mermaid
flowchart LR
  Old[Before upgrade] --> Company[Company token] --> MCP[MCP]
  New[After upgrade] --> Consent[Team key or mapped employee login] --> DM[Dense-Mem token] --> MCP
```

### Private Control checks

| Control portal location | Purpose |
| --- | --- |
| **Settings → SSO runtime** | The public base URL used for MCP and the employee sign-in callback, the effective authority mode and reason, and the active grant count. |
| **Identity & access → OAuth connections** | Active grants by team, client, sign-in source, subject, resource, scopes, and timestamps. **Revoke** asks for confirmation and is audited. |

| Private control route | Purpose |
| --- | --- |
| `GET /control/api/oauth/status` | Resolved authority, reason, shared `public_base_url`, and active grant count. |
| `GET /control/api/oauth/grants` | Active grants; optional `team_id`, `limit`, and `offset`. |
| `DELETE /control/api/oauth/grants/{grantId}` | Revoke a grant and its tokens. |

Mode meanings and repairs are in [Configuration]({{ '/Configuration/#mcp-oauth-authority' | relative_url }}). An `unavailable` mode returns `503` from discovery until an operator corrects the public base or restores access to runtime settings. To diagnose a connection, compare its recorded resource with the complete URL in the client and check the current key or membership for the recorded team.

### Leaked OAuth Token Or Key

1. Record the UTC window, correlation IDs, and suspected team, client, and grant. Find the grant in **OAuth connections**.
2. For a leaked `dmoa_` or `dmor_` token, revoke its grant. This ends the access and refresh tokens together: the next MCP call returns `401`, and a refresh attempt fails with `invalid_grant`. If a rotated refresh token was replayed, Dense-Mem has already revoked the family; confirm `reason_code=refresh_replayed`.
3. For a leaked team API key, rotate or revoke the credential as described in [Portals And API Keys]({{ '/Portals-And-API-Keys/#create-and-rotate' | relative_url }}). The same transaction revokes every grant approved with that key. Reconnect legitimate hosts with the new key.
4. For a compromised SSO account, disable the identity, mapping, entitlement, or provider. Affected grants fail on the next call or refresh. Disabling the provider revokes its grants. Revoke any remaining grants for that subject explicitly.
5. Verify: the old token returns `401`, `stage=oauth_revoke` records the `revocation_reason`, and the audit log contains the revocation or key change. Connections that use another grant and an unaffected key or membership continue to work.

Diagnostic fields and reason codes are in [Telemetry]({{ '/Telemetry/#mcp-oauth-diagnostics' | relative_url }}).

## Transfer A Team Between Installations

**Online team transfer is retired.** [PR #1240](https://github.com/markhuangai/dense-mem/pull/1240)
removed the portal workflow and server protocol from `main`.
The following procedure applies to images that include
`20261231135819_retire_team_transfer.sql`. Check the target image against the
[migration manifest](https://github.com/markhuangai/dense-mem/blob/main/migrations/postgres/v3.sha256).
For earlier images, follow the upgrade instructions for that release.

[Issue #1235](https://github.com/markhuangai/dense-mem/issues/1235) tracks a
proposed offline copy utility. This upgrade provides no copy command.

### Transfer Contents And Limits

The upgrade converts existing data in place. It never copies a team to
another installation or deletes one. A published team keeps its current
IDs, credentials, ownership, Evidence, provenance, Topics, settings and
search data. Existing deletions and access restrictions still apply.

### Interrupted Transfer

Follow [V3 database entry](#v3-database-entry) on each installation
independently. Stop writers and verify an offline restore first. The installer
uses the state recorded in the local database, even if the other host is gone.

| Local state before upgrade | What to verify after upgrade |
| --- | --- |
| Destination already published | The team is independent and keeps its current local state, even if the original host missed the final acknowledgement. |
| Original paused before release | The temporary pause is gone and the original team is active again. |
| Original released and archived | The team stays archived. Automatic provisioning is detached and active SSO memberships on that team are revoked. |
| Unpublished import | Staged data, reservations, jobs and protocol keys are discarded. There is no job to resume. |

Remove the [old ingress rule]({{ '/Public-HTTPS-And-Redis/#team-transfer-ingress' | relative_url }}).
If validation fails, follow [startup recovery](#if-startup-stops).
The migration is irreversible. Restore the verified backup only before
reopening writes. After writes resume, repair forward.

### Privacy After Transfer

Transfer copy holds expire automatically. Authorized local erasures resume.
If a local purge was waiting for a remote acknowledgement, the installer
verifies the result and marks the operation complete without purging twice.
It discards requests made only on the other host.

The installer marks pending erasures that target a sealed migration archive
directly as failed with `archive_target`. Use the original writer's
[private erasure](#private-memory-erasure) to cover the affected copies.

If Maya erases her notes on the new installation, `completed` covers that
installation only. Handle any retained copy on the original installation
and any backups separately.

## Audit retention upgrade

Migration `20261229180059` installs the audit retention safeguards. These
steps assume the target image also includes `20261231135819`. For an earlier
installer, use its release guide before upgrading.

The **first server startup after upgrade** can permanently
delete eligible audit events older than 30 days before Control is available.
This applies even when audit export is disabled.

Before upgrading, preserve the events you need.
Stop writers and verify an offline backup by restoring it in isolation.
A rollback of the schema cannot reconstruct deleted rows. Restore only
before reopening traffic. After writes resume, repair forward.

Check the [effective setting]({{ '/Configuration/#audit-log-retention' | relative_url }})
and protected console events named `audit_retention`. Compare the run ID,
stage, cutoff, scanned and deleted counts, SQLSTATE and next attempt.
For a lock timeout, check for overlapping maintenance and confirm a later
successful batch. A protected record can remain after a successful sweep.

## Backup

Use a PostgreSQL backup/PITR policy matching durability requirements. For a custom-format logical backup of the quickstart stack, run this from the directory containing its `compose.yaml` and `config.yaml` with the original Compose inputs available. It uses `pg_dump` from the running `postgres` container, with that container's database/user settings:

```bash
(
  set -eu
  umask 077
  backup_dir=$(mktemp -d ./dense-mem-backup.XXXXXXXX)
  if docker compose exec -T postgres sh -c \
    'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' \
    > "$backup_dir/dense-mem.dump.partial"; then
    mv "$backup_dir/dense-mem.dump.partial" "$backup_dir/dense-mem.dump"
    printf '%s\n' "$backup_dir/dense-mem.dump"
  else
    dump_status=$?
    printf '%s\n' "Backup failed; incomplete output remains in $backup_dir" >&2
    exit "$dump_status"
  fi
)
```

Each invocation creates a fresh private directory; it cannot truncate an earlier archive. Only a successful dump is renamed to `dense-mem.dump` and printed as complete. A failure returns nonzero and leaves only `.partial` output, if any. Treat that output as incomplete. A successful dump is only the start of isolated restore verification.

Protect and retain verified archives outside the database host according to policy. Record database/server versions, schema, pgvector, active search contracts, checksums, and protected configuration references. Record WAL coverage separately when using physical recovery. A single-database dump does not include cluster roles; retain the required role definitions securely. Redis is not a full backup. See PostgreSQL 18's [`pg_dump` procedure](https://www.postgresql.org/docs/18/app-pgdump.html).

## Restore And Disaster Recovery

Choose the recovery path that matches the backup:

| Backup | Isolated recovery path |
| --- | --- |
| Custom-format logical archive from `pg_dump -Fc` | Use [`pg_restore`](https://www.postgresql.org/docs/18/app-pgrestore.html) into an empty, compatible database with required source roles and extension packages available, including pgvector. Preserve ownership and grants. For a pre-cutover archive, follow the [staged restore below](#pre-cutover-custom-format-restore). A logical archive is not a physical base backup for WAL replay. |
| Physical base backup and continuous WAL archive | Restore the matching physical base backup and replay its continuous WAL archive using PostgreSQL 18's [continuous archiving and PITR procedure](https://www.postgresql.org/docs/18/continuous-archiving.html). This requires the matching physical recovery inputs; the logical dump above does not provide them. |

1. Restore the selected backup into an isolated environment using its matching recovery path; keep application writers stopped.
2. Restore compatible protected configuration; verify schema, pgvector, ownership, RLS, and search contracts.
3. Check canonical counts, representative traces, private isolation, and current/temporal recall.
4. Verify derived reconciliation and worker lease recovery.
5. Restore traffic only through the authorized deployment procedure.

Do not restore erased private content by resetting a space generation. After incompatible migrations or new writes, retain compatible readers/writers and recover forward as required.

### Pre-Cutover Custom-Format Restore

Use a new, isolated database with the source roles available. Run each `pg_restore` stage with `--exit-on-error --single-transaction`. Preserve archive ownership and grants.

1. Restore the schema with `--section=pre-data`.
2. Load `public.memory_spaces` with `--data-only --schema=public --table=memory_spaces`. Legacy inline scope checks consult this table while dependent rows are copied.
3. Create a remaining-entries list with `pg_restore --list` and comment out only the `TABLE DATA public memory_spaces` entry. Restore with `--section=data --section=post-data --use-list=<remaining-entries>`.

If a stage fails, stop the rehearsal and use a fresh isolated database for the retry. After all stages succeed, verify the pre-cutover catalog and preserved history with the restricted runtime role.

## PostgreSQL Statement Statistics

The example Compose files preload `pg_stat_statements` ([Compose server tuning]({{ '/Configuration/#compose-server-tuning' | relative_url }})). Create the extension once as the database superuser; application migrations cannot, because restricted deployments migrate as a non-superuser and the extension is not trusted.

```bash
docker compose exec postgres sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements;"'
docker compose exec postgres sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "SELECT calls, round(total_exec_time) AS total_ms, round(mean_exec_time::numeric, 2) AS mean_ms, rows, left(query, 120) AS query FROM pg_stat_statements ORDER BY total_exec_time DESC LIMIT 20;"'
```

Compare a statement with the `sql_fingerprint` in `slow_postgres_query_summary` events ([Telemetry]({{ '/Telemetry/#postgresql-load-diagnostics' | relative_url }})). Reset the statistics with `SELECT pg_stat_statements_reset();` before measuring a change.

Migrations `20261129020000` to `20261129020003` rewrite the memory-space row-level security policies, replace two space helper functions, check Remember partitions once per item, and replace the private-hold deletion guard. Apply them as an offline upgrade under [offline upgrade policy](https://github.com/markhuangai/dense-mem/blob/main/adr/architecture.md#offline-upgrades): stop all application services, verify quiescence and a restore-tested backup, then start the new image so it migrates before serving. Each migration checks the exact definitions it replaces and runs in one transaction, so a failed check rolls back and leaves the previous definitions in place. The policy rewrite also stops after a 5-second lock wait; with application services stopped it does not wait.

## Routine Maintenance And Shutdown

Monitor locks, slow queries, connection budget, vacuum/analyze, disk/WAL, backups, provider failures, search/organization convergence, diagnostic retention, and coordination health. More application replicas increase database/provider pressure.

Graceful shutdown stops admission and cancels request/worker contexts before closing dependencies. A forced disconnect can leave a client uncertain about delivery; retain operation identity. Keep support bundles bounded and protect operational credentials and admitted text.

The [YAML Compose template](https://github.com/markhuangai/dense-mem/blob/main/examples/docker-compose.config-v2.yml) sets `stop_grace_period: 60s` on `server`. Existing deployments adopt this setting through their Compose files and overrides. Updating a container image leaves a copied Compose file unchanged. Docker allows the process up to this window before forced termination. Clean exits can finish sooner, and shutdown or flush failures remain possible.

Check the effective allowance using the deployment's Compose files, deployment inputs, profiles, and project selection. Filter the rendered configuration to avoid exposing credentials. This command requires `jq` and selects the `server` service.

```bash
docker compose config --format json | jq '.services.server.stop_grace_period'
```

Inspect the stopped container with `docker inspect CONTAINER_ID | jq '.[0].State | {ExitCode, OOMKilled, FinishedAt}'` for `ExitCode`, `OOMKilled`, and `FinishedAt`. Correlate those fields with the application info log `shutting down server` and retained Docker events for the same container and stop interval. A stop signal followed by `SIGKILL` near the effective timeout supports timeout escalation. Exit code `137` alone leaves the cause unconfirmed. Check OOM state and host diagnostics for memory pressure or other external kills. Log filtering can hide the application's shutdown message.

An explicit CLI timeout such as `docker compose stop --timeout 10 server` or a later Compose override file can shorten the window and force termination while work is draining. For example, merge this override after the main file for `server`. Preserve the deployment's file order when checking the effective configuration.

```yaml
services:
  server:
    stop_grace_period: 15s
```
