---
title: "Telemetry"
permalink: "/Telemetry/"
legacy_source: "Telemetry.md"
workflows: ["diagnose","deploy"]
---

# Telemetry

Telemetry explains operational health and cost. PostgreSQL trace, lifecycle, conflict, and audit records establish individual durable outcomes. A metric counter alone cannot prove memory state or delivery.

## Observation Surfaces

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart LR
  Operation["Authenticated operation"] --> Metrics["Bounded aggregate metrics"]
  Operation --> Logs["Structured console and operation logs"]
  Operation --> Captures["Protected admitted payload captures"]
  Metrics --> Scrape["Protected /metrics"]
  Scrape --> Prometheus --> Grafana
  Metrics --> OTLP["Optional OTLP export"]
  Operation --> Usage["Local usage buckets"]
  Usage --> Control
  Logs --> Control["Private operator investigation"]
  Captures --> Control
```

In builds containing [#1190](https://github.com/markhuangai/dense-mem/issues/1190), Control shows the last hour of team activity and dependency checks through `GET /control/api/metrics`. Open Logs for a failed request or follow a saved investigation link. These views work independently of Prometheus. Check the deployed image and [remove retired settings]({{ '/Configuration/#telemetry-and-logging' | relative_url }}) before upgrading.

For a team's request rate, open **Dense-Mem Team and Credential Usage** in [Grafana](https://github.com/markhuangai/dense-mem/blob/main/examples/grafana/README.md), select the team and read **Team request rate**. It groups traffic by attribution. Use **Requests by credential** to filter by key. Restrict dashboard and datasource access to authorized operators. A team filter alone provides no access control.

Move reports using the retired `GET /control/api/telemetry` to the monitoring system. Use the panel's PromQL with your job and time window in the Prometheus query API. Authenticate separately with monitoring credentials. Keep Control and scrape tokens out of report queries. See [query examples](#query-examples).

## Active Metrics

| Family | Current signals |
| --- | --- |
| MCP tools | `densemem_mcp_tool_duration_seconds` by tool and outcome, `densemem_mcp_stage_duration_seconds` by tool, stage and outcome. |
| HTTP | `densemem_http_requests_total`, `densemem_http_request_duration_seconds`. |
| Embeddings | `densemem_embedding_requests_total`, `densemem_embedding_errors_total`, `densemem_embedding_duration_seconds`, `densemem_embedding_tokens_total`. |
| Remember | `densemem_remember_acknowledgements_total`, `densemem_remember_acknowledgement_duration_seconds`. |
| Recall | `densemem_recall_requests_total`, `densemem_recall_duration_seconds`, `densemem_recall_results`. |
| Feedback | `densemem_recall_feedback_total`, `densemem_recall_feedback_quality_score`. |
| Assessment | `densemem_assessor_requests_total`, `densemem_assessor_duration_seconds`, `densemem_assessor_tokens_total`, `densemem_assessor_validation_failures_total`, `densemem_assessor_validation_field_failures_total`. |
| Topic maintenance | `densemem_topic_maintenance_batches_total` by `stage` and `outcome` (`ok`, `failed`, `interrupted`), `densemem_topic_maintenance_slow_lock_wait_seconds` by `lock`. |
| Usage/cost | `densemem_ai_operation_tokens_total`, `densemem_ai_operation_cost_usd_total`, `densemem_ai_operation_items_total`, `densemem_ai_operation_unpriced_total`. |

The [collectors](https://github.com/markhuangai/dense-mem/tree/main/internal/observability) define the labels. The [dashboard queries](https://github.com/markhuangai/dense-mem/blob/main/examples/grafana/generate_dashboards.mjs) define the scope and prerequisites for each panel. Queries, source text, operational credentials, result IDs, and comments do not belong in metric labels. System-only assessor and Topic maintenance series have no team/profile labels.

The embedding request and duration families count every attempted chunk or retry, including capacity waits, for Remember, session intake, search reconciliation, Recall, and Topic embedding backfill. The error family counts terminal failures and deadlines. Provider-attempt usage tracks dispatched HTTP calls separately.

On the optional multi-hop path, `densemem_operation_provider_tokens_total` counts [Decision-reported assessment tokens](https://github.com/markhuangai/dense-mem/blob/main/internal/observability/prometheus_metrics.go#L329-L347) once. The [OTLP metrics export](https://github.com/markhuangai/dense-mem/blob/main/internal/observability/otlp_metrics.go#L23-L33) preserves the operation label `recall_evidence_assessment` separately from `recall_reranking`.

The embedding and operation-log behavior described here is introduced by [application revision 422d9567](https://github.com/markhuangai/dense-mem/commit/422d956707fc32569a7c9c71bf7d454baf9b1b68) and takes effect when a build containing that revision is deployed.

A Topic maintenance batch stopped because maintenance was paused, disabled, outside its window, or shutting down counts as `interrupted`, not `failed`. Lock waits enter the histogram from one second, the same threshold as the `topic maintenance lock wait` event.

### Investigate MCP latency

The basic MCP timing and tracing described here were introduced in [application revision c1a46bcc](https://github.com/markhuangai/dense-mem/commit/c1a46bcc05b132f6bbcdd834f44aac6ed06a0141). The SQL timing and multi-hop limits below describe the [application source](https://github.com/markhuangai/dense-mem/blob/main/internal/observability/mcp_timing.go#L11-L16), not the original tracing revision. Each measurement requires a deployed build that includes its collector.

1. In **Dense-Mem Performance and Dependencies**, select **MCP tool** and check the number of calls alongside p50, p95 and p99. Compare the same application outcome over the same window. The timer runs from tool handler entry through result construction. Authentication, discovery, lookup rejection and response delivery fall outside it.
2. Select **MCP stage** for execution counts and p95. For `recall_memory`, use **Read operation → evidence_recall** to inspect SQL, fusion and hydration. Each authorized space can produce a separate read. Repeated attempts and nested or overlapping stages make these durations unsuitable for addition.
3. On the protected server console at DEBUG or TRACE, locate `mcp_tool_timing` by trusted team, profile, correlation and time. Compare each `offset_us` and `duration_us` with the call's `elapsed_us`. A long `provider_wait` points to capacity contention. A long `provider_attempt` points to work after admission. During parallel Recall, `join` measures the remaining wait for embedding once lexical work ends.
4. With trace export configured, look up the console's `trace_id` in your OTLP trace viewer. The local `mcp.<tool>` root links to `mcp.stage.<stage>` children. The stage collector retains up to 64 intervals per call, or up to 512 for [opt-in multi-hop Recall]({{ '/Recall-Ranking/#optional-evidence-led-multi-hop' | relative_url }}). The protected DEBUG SQL timing collector retains up to 256 intervals for ordinary Recall and Trace, or up to 4,096 for opt-in multi-hop Recall. SQL timing records contain offsets, not SQL statements or parameters. Check `omitted`, `sql_omitted`, dropped spans and failed batches. Enabled histograms still count every execution. With telemetry disabled, console timings remain available at the same log levels.

Once a multi-hop request enters the policy, the [Recall request metrics](https://github.com/markhuangai/dense-mem/blob/main/internal/recall/recall.go#L128-L140) count one call through its final access check, not a call per lookup. A denial at that check records an error and zero results. Use the separate [initial-search timing](https://github.com/markhuangai/dense-mem/blob/main/internal/recall/recall.go#L182-L190) to measure the first search.

Use Recall feedback to investigate quality concerns. Compare matched Recall@1/5/10 and supporting-text recovery before accepting an apparent speedup. A fast empty result can hide lost context.

## Operation Logs And Protected Captures

Correlation searches use an indexed exact lookup. If pending operation logs cannot be written but saved history remains readable, the Logs panel shows saved results and their exact saved total with a warning that recent events may be missing. Refresh after the writer recovers to clear the warning.

One process logger supplies structured console output and the PostgreSQL operation-log sink. The sink is required for readiness; gaps and recovery remain visible. Startup/pre-attachment output is console-only and is not claimed as persisted history.

With operation-log maintenance enabled by the deployed build, routine PostgreSQL queries and routine MCP lifecycle and progress events go to the console at DEBUG. Query errors, slow-query summaries, and progress delivery warnings continue to reach the database at eligible levels. Protected Topic failure chunks and manifests remain available at DEBUG on the private console during a database logging gap.

PostgreSQL checks the size of operation-log partitions, including indexes and TOAST, every minute or 50 committed batches. Maintenance drops expired UTC days, prunes rows at the rolling cutoff, and reclaims the oldest completed days if storage exceeds the threshold. A burst can cross the threshold between checks. The measurement excludes WAL and temporary migration storage. If pruning cannot bring usage below the threshold, database logging pauses while console logs continue. The Logs panel reports the gap. Readiness continues to verify that a probe insert can run and roll back.

Use `operation_log_storage_budget_exceeded` to check measured bytes against the effective threshold. Raise `OPERATION_LOG_MAX_MIB` if the current log volume needs more storage. Database logging resumes once measured usage is at or below 95% of the threshold and reports the dropped event count in `operation_log_gap_recovered`. [Application PR #983](https://github.com/markhuangai/dense-mem/pull/983)

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Correlation["Correlation ID and operation window"] --> Invocation["Admitted invocation<br/>Execution / replay / conflict"]
  Invocation --> Attempt["Canonical attempt<br/>Phase, hash and retry eligibility"]
  Attempt --> Detail["Authorized detail view"]
  Detail --> Capture["Capture availability, manifests,<br/>chunks and truncation"]
  Capture --> Receipt["Preparation / write observation /<br/>disconnect / unknown receipt"]
```

| Private route | Investigation |
| --- | --- |
| `/control/api/logs` | Severity, correlation, request/attempt, and bounded classification filters. |
| `/control/api/remember-invocations` | Admitted call list. |
| `/control/api/teams/{teamId}/remember-invocations/{invocationId}` | Selected invocation detail and authorized captures. |
| `/control/api/remember-attempts` | Canonical attempt diagnostics. |
| `/control/api/teams/{teamId}/remember-attempts/{attemptId}` | Selected attempt detail. |

Admitted exact fields/text can remain in bounded protected diagnostics. Initial security rejection is content-free. Configured operational credentials and authentication material are protected in supported serialized forms; field names or secret-like user phrases alone do not trigger masking. Public errors, audit, metrics, and exports retain separate exposure contracts.

Remember body captures expire after seven days, subject to applicable holds and erasure. Unavailable, expired, or truncated captures are incomplete evidence. A captured response write does not prove caller delivery. Operation-log retention is configured separately in [Configuration]({{ '/Configuration/#telemetry-and-logging' | relative_url }}).

Topic maintenance diagnostics join trusted team/actor, correlation, operation, run, batch, assessment, and provider-exchange identities. Complete protected DEBUG chunks are stdout-only and independent of optional telemetry. Preserve the full operation window and validate manifest hashes and chunk counts; missing required chunks cannot establish a diagnosis. Successful publication observations occur after transaction/audit success. Rejected assessment receipts can include bounded server-owned validation identifiers; absence does not imply success.

### Remember Progress Diagnostics

Remember progress uses the process logger and configured level policy. [MCP Clients]({{ '/MCP-Clients/#remember-progress' | relative_url }}) describes user-visible status.

| Event | Level and evidence |
| --- | --- |
| `mcp_progress_eligibility` | DEBUG: response mode, protocol and eligibility reason; no token value before admission. |
| `mcp_progress_sending` / `mcp_progress_delivered` | DEBUG: trusted team/profile and correlation, request/invocation identity, protected token, stage, sequence, write budget and delivery duration. |
| `mcp_progress_delivery_failed` | WARN: causal error, elapsed time, reason and disabled state; correlate with the terminal MCP and HTTP delivery events. |

Collect the complete server console operation window, including `remember_request_payload` and `ai_exchange_payload` at DEBUG. Reconstruct protected chunks by exchange/direction and verify counts/hashes. Required provider bodies are console-only and remain available with optional telemetry disabled; the control log summary alone cannot prove complete capture. Use existing phase, processing-failure and invocation events for cause, retry eligibility, canonical attempt, request hash and final outcome. Initial security rejection remains content-free.

Assessment and embedding HTTP response records can include `provider_request_id` in builds containing [the HTTP diagnostics implementation](https://github.com/markhuangai/dense-mem/blob/main/internal/observability/diagnostic_http.go). This optional field comes from one safe `X-Request-Id` response header, bounded to 128 ASCII bytes. Missing, ambiguous, unsafe, or credential-bearing values are omitted. Capture uses the existing DEBUG console events at DEBUG or TRACE, including with optional telemetry disabled.

For provider support, set `LOCAL_ID` to the trusted Dense-Mem `invocation_id` or `exchange_id` for the failed call. Select its failed HTTP responses from the retained JSONL server console window:

~~~bash
jq -c --arg id "$LOCAL_ID" '
  select(.msg == "ai_exchange_payload" and .direction == "response"
    and (.status_code // 0) >= 400
    and (.invocation_id == $id or .exchange_id == $id))
  | {invocation_id, exchange_id, status_code, provider_request_id}
' server-console.jsonl
~~~

Give provider support the `provider_request_id` when present. Dense-Mem's `invocation_id` and `exchange_id` identify the local call and HTTP exchange. A `null` provider ID in this selection means the field was absent from the log record. The selection prints correlation fields, HTTP status, and the upstream ID only.

### MCP OAuth Diagnostics

Release v2.9.2 introduces these records; see [implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }}). Each built-in OAuth step logs `correlation_id`, `stage`, and `reason_code`, with `team_id`, `grant_id`, and `oauth_client_id` when known. INFO is enough to identify every failure; DEBUG and TRACE add timings and decision details. Logs never contain raw team keys, codes, verifiers, `dmoa_`/`dmor_` tokens, client secrets, or browser cookies.

| `stage` | Level | Common `reason_code` values |
| --- | --- | --- |
| `oauth_discovery` | WARN | `public_base_url_invalid` |
| `oauth_dcr` | INFO / WARN | `invalid_redirect_uri`, `invalid_client_metadata`, `body_too_large`, `client_limit_reached`, `rate_limited` |
| `oauth_cimd` | INFO / WARN | `ssrf_blocked` (IP literal, `localhost`, or a non-global address at connect time), `redirect_blocked`, `invalid_client_id_url`, `fetch_failed`, `body_too_large`, `content_type_invalid`, `client_id_mismatch` |
| `oauth_authorize_init` | DEBUG / WARN | `client_unverified`, `invalid_redirect_uri`, `pkce_required`, `pkce_plain_rejected`, `invalid_target`, `invalid_scope`, `duplicate_parameter`, `malformed_query` (#885), `rate_limited` |
| `oauth_consent_auth` | WARN | `provider_list_unavailable`, `key_invalid`, `key_revoked`, `key_expired`, `sso_key_entitlement_denied`, `team_not_entitled`, `sso_session_invalid`, `sso_csrf_invalid`, `sso_identity_inactive`, `csrf_invalid`, `cross_site_blocked`, `request_unknown`, `request_expired`, `request_consumed`, `browser_mismatch`, `scope_unsatisfiable`, `rate_limited` |
| `oauth_consent_approve`, `oauth_consent_deny` | INFO | None; records team, profile, method, scopes, and resource. |
| `oauth_token_exchange`, `oauth_token_refresh` | INFO / WARN | `pkce_mismatch`, `pkce_verifier_invalid`, `code_invalid`, `code_expired`, `code_replayed`, `refresh_invalid`, `refresh_expired`, `refresh_replayed`, `client_mismatch`, `resource_mismatch`, `resource_retired`, `redirect_mismatch`, `invalid_scope`, `grant_revoked`, `key_rotated`, `underlying_auth_revoked`, `sso_entitlement_lost`, `sso_entitlement_stale`, `sso_entitlement_refresh_failed`, `sso_provider_disabled` (#885); `revoked_family=true` marks a replay revocation. |
| `oauth_protocol` | WARN / ERROR | `rate_limited` on `/oauth/token`, `internal_error` |
| `oauth_revoke` | INFO | No `reason_code`; `revocation_reason` is `client_revocation`, `user_revocation`, `operator_revocation`, `key_rotated`, `key_revoked`, `key_retired`, `team_deleted`, or `sso_provider_disabled`. A rate-limited `/oauth/revoke` logs WARN `rate_limited`. |
| `mcp_oauth_auth` | WARN | `token_expired`, `token_unknown`, `grant_revoked`, `resource_mismatch`, `unsupported_bearer_format` (reconnect through Dense-Mem), `key_rotated`, `subject_mismatch`, `scope_lost`, `sso_entitlement_lost`, `refresh_token_as_bearer`, `surface_forbidden` |
| `oauth_prune` | DEBUG / INFO / WARN | `store_unavailable` |

Entries marked #885 come from the pending [application change #885](https://github.com/markhuangai/dense-mem/pull/885). With it:

- `malformed_query` reports an authorize request whose query has an invalid percent escape or a literal `;`. The response is a non-redirecting `invalid_request`, and the record carries no parameter value.
- `sso_provider_disabled` reports a code exchange whose SSO provider was disabled or retired before the grant was stored. The code is not consumed.
- Records that describe an SSO grant add `provider_id_hash`, the same key SSO records use: the first 16 hex characters of the SHA-256 of the provider ID.
- `oauth_prune_completed` adds `clients_retained_for_history`. This counts clients old enough to prune that are kept only because a revoked or expired grant still references them. The record is INFO when a pass deletes something and DEBUG otherwise.

Start from the failed request's `X-Correlation-ID` response header when the host exposes it. Otherwise, `/control/api/logs` filters by team, event, severity, and correlation. Filter `stage` and `reason_code` in the console JSON:

~~~bash
docker compose -f compose.yaml logs --no-color --no-log-prefix server |
  jq -Rc --arg id "$CORRELATION_ID" \
    'fromjson? | select(.correlation_id == $id and ((.stage // "") | test("oauth")))'
~~~

During the public URL upgrade, a pre-listener error identifies `public_base_url_conflict` or `public_base_url_invalid`. A retained scoped grant may show the revocation reason `public_base_url_cutover`. For a client still using a retired audience, check its full resource, the OAuth stage and the rejection reason. [Upgrade and repair]({{ '/Configuration/#base-path-upgrade-check' | relative_url }})

Replay and operator revocations also write audit events. Interpretation and response steps are in [Operations Runbook]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }}).

### PostgreSQL Load Diagnostics

These events arrive with release v2.9.2; see [implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }}). Each survives `logging.level` set to `info`.

| Event | Where and level | Fields |
| --- | --- | --- |
| `slow postgres query` | Console WARN, one per statement over `postgres.slow_query_threshold_ms` | `sql`, `rows`, `duration_ms`, `sql_fingerprint`, correlation |
| `slow_postgres_query_summary` | Operation log and console WARN, one per fingerprint per 60-second window (at most 256 fingerprints, then `untracked`) | `sql_fingerprint`, `sql` (bounded prefix), `sql_bytes`, `sql_truncated`, `count`, `total_duration_ms`, `max_duration_ms`, `window_start`, `window_seconds` |
| `operation_log_persist_failed` / `operation_log_persist_recovered` | Console WARN / INFO, once per sink failure episode | `error`, `batch_size`, `retained_rows`, `queued`, `retry_after_ms` / `failure_duration_ms` |
| `operation_log_events_dropped` | Console WARN, once per drop episode | `reason`, `dropped_events`, `dropped_total`, `queued` |
| `operation_log_gap_recovered` | Operation log marker `operation log gap recovered`, mirrored to the console | `dropped_events` |
| `operational_ledger_collection_failed` / `_recovered` | Console WARN / INFO on a change; a result, failure or success, answers scrapes for 15 seconds | `error`, `cached_until` |
| `private_memory_erasure_table_purged`, `_hold_check`, `_lease_renewed` | Console and operation log INFO; content-free | `operation_id`, `attempt`, `fence`, `table`, `phase`, `rows`, `elapsed_ms`, `destination_count` |
| `private_memory_erasure_lock_timeout`, `_renewal_failed`, `_claim_lost` | Console and operation log WARN | the fields above plus `error_code` |
| `topic maintenance lock wait` | INFO from 1 second, WARN from 10 seconds | `lock` (`state`, `run`, `team`, `catalog`, `batch_fence`), `phase`, `wait_ms`, `run_id`, `batch_id`, `team_id`, `stage` |
| `topic maintenance preparation` | INFO, one per turn | adds `admission` (`admitted`, `run_unavailable`, `team_locked`, `no_work`, `stale`) and `stage` |
| `topic maintenance tick` | INFO, one per scheduler pass, also when no turn is claimed | `turns`, `admitted`, `blocked`, `duration_ms` |

Sink health events never queue back into the failing sink, so read them from the server console. Reconstruct a Topic failure payload from its `topic_failure_payload` records: consecutive chunks are packed into records of at most 16 KiB, so join the bodies in `index` order up to `count` and compare the result with the unchanged `sha256` and `original_bytes`.

A Recall failure caused by a cancelled request context is not persisted as an ERROR row; the operation-log service rejects the already-cancelled record and counts an `admission_canceled` gap. A PostgreSQL failure such as a SQLSTATE error is persisted as ERROR `postgres query`.

## Migration Observations

Capture startup migration events with the console logger at INFO or more verbose. Before the operation-log sink attaches, they are console-only. See [logging configuration]({{ '/Configuration/#telemetry-and-logging' | relative_url }}) for `logging.level` and [PostgreSQL settings]({{ '/Configuration/#postgresql-and-pgvector' | relative_url }}) for migration deadlines.

All event names below start with `evidence_only_migration_`. Group an execution by `migration_execution_id`.

| Event suffix | Meaning |
| --- | --- |
| `started`, `progress` | Current phase/work unit, elapsed time, metric/unit, completed/total/remaining counts, and last meaningful progress time. |
| `heartbeat` | Liveness every ten seconds; does not advance `last_progress_at`. |
| `wait` | Current wait type/event and blocker count, without query text. |
| `completed`, `skipped` | The final `completed` record carries the verified outcome and receipt. `skipped` identifies no newly attempted migration work; receipt verification still follows. |
| `blocked`, `failed`, `cancellation_requested`, `capture_incomplete` | Bounded failure or cancellation information and diagnostic-capture state. Cancellation request alone does not establish rollback. |

~~~mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Observe["Phase + count observations<br/>Attempted transaction-local work"] --> Verify["Verify this execution's outcome"]
  Verify -->|"committed"| Commit["Committed receipt<br/>Durable result"]
  Verify -->|"rolled_back"| Rollback["Transaction aborted<br/>No durable cutover"]
  Verify -->|"not_started"| Absent["No cutover<br/>transaction started"]
  Verify -->|"unconfirmed"| Unknown["Inspect retained state<br/>Outcome unknown"]
~~~

Only `completed` with `transaction_outcome=committed` and a verified receipt establishes the durable result. `committed_work` identifies new committed work; `previous_commit_verified` identifies an already-applied or concurrent winner's receipt. `rolled_back` requires PostgreSQL to report this attempt's transaction aborted. Missing or unreconciled outcome evidence remains `unconfirmed`.

| Metric | Count meaning |
| --- | --- |
| `counted` | Exact counted rows. |
| `affected` | PostgreSQL command row count; it does not measure rows scanned or values changed. |
| `matched` | Matching legal holds. |
| `verified` | Retained fingerprints whose equality check passed. |
| `completed` with unit `tables` | Completed table work units, including checked absent tables. |

Unknown totals and remaining work stay unknown. Long SQL statements can have no intermediate row count. Repeated observations are coalesced to at most once per second; phase/table boundaries and final counts are retained. ETA is unavailable.

A committed migration can have incomplete capture. `capture_reason` records notice-capture problems; `wait_observation_unavailable` separately records wait-probe degradation and remains set if sampling later recovers. The first failed wait sample reports `wait_observation_failure_reason`; it does not overwrite an existing notice-capture reason. Preserve the complete console window and investigate each reported cause. `collection_queries` counts additional client round trips, while `sql_notices` counts captured database notices.

Collect one startup execution from the bundled stack:

~~~bash
docker compose -f compose.yaml logs --no-color --no-log-prefix server |
  jq -Rc --arg run "$MIGRATION_EXECUTION_ID" \
    'fromjson? | select(.migration_execution_id == $run)'
~~~

Set `MIGRATION_EXECUTION_ID` to the observed execution ID. WARN-level filtering hides INFO progress. Wait observations do not authorize terminating blockers. Follow [Operations Runbook]({{ '/Operations-Runbook/#evidence-only-cutover' | relative_url }}) for cutover, recovery, and subsequent organization rebuilding.

## Dashboard States

| Observation | What to check |
| --- | --- |
| Zero embedding errors | Confirm there were embedding requests in that window. Zero errors can be a valid result. |
| No feedback or cost value | Check for recorded feedback, missing provider usage and unpriced operations. Treat incomplete cost as unknown. |
| Scrape health is zero | Prometheus can answer queries but failed to scrape Dense-Mem. Check the target, network and scrape token. |
| Grafana reports a datasource error | Check Grafana's connection to Prometheus and its permissions. Query failure says nothing about traffic volume. |
| Canonical ledger collection failed | Treat lifecycle values as stale until collection recovers. |

## Cost Rate Card

The control telemetry pricing panel configures optional verifier input/output, embedding input, and per-model rates. [Configuration]({{ '/Configuration/#telemetry-and-logging' | relative_url }}) owns the setting keys. Prices are USD per million tokens and are estimates, not provider invoices.

The server snapshots rates through the normal configuration cache. Missing/invalid rates or unavailable usage leave affected work unpriced. Provider-reported usage and tokenizer estimates retain their source labels. Mixed-owner background accounting remains at supported team scope; do not fabricate per-profile allocations. Report unavailable usage explicitly.

## Query Examples

A report can use the following five-minute rate for an authorized team. Set the actual job and team ID. For the dashboard's treatment of a new series' first sample, use the full **Team request rate** expression from its [definition](https://github.com/markhuangai/dense-mem/blob/main/examples/grafana/generate_dashboards.mjs#L269).

```promql
sum by (team_id, attribution) (
  rate(densemem_usage_http_requests_total{job="dense-mem",team_id="<team-uuid>"}[5m])
)
```

For Recall activity and latency, use the same job and team selectors.

```promql
sum by (outcome) (
  rate(densemem_recall_requests_total{job="dense-mem",team_id="<team-uuid>"}[5m])
)
```

```promql
histogram_quantile(0.95,
  sum by (le) (rate(densemem_recall_duration_seconds_bucket{job="dense-mem",team_id="<team-uuid>"}[5m]))
)
```

Use bounded windows and supported scope labels. Select the scrape job in Grafana or add a matching `job` selector to PromQL. Diagnose changes with activity, latency, errors, and source readiness together.

## Enterprise Exports

OTLP is opt-in and requires telemetry. Traces and metrics use independent OTLP/HTTP protobuf destinations. LangSmith can receive traces; use a compatible metrics destination for metrics. Destination/header configuration is owned by [Configuration]({{ '/Configuration/#enterprise-exports' | relative_url }}).

| Export | Content and limits |
| --- | --- |
| OTLP | Allowlisted content-free operation metadata. No queries, Evidence bodies, raw result IDs, or credentials. Trace queue 2048, batches 512; export/shutdown bounds five seconds; metrics every 60 seconds. |
| Audit NDJSON | Control-admin download; default page 100, maximum 1000 events and 1 MiB. |
| Diagnostic JSON | Control-admin sanitized operational bundle, capped at 1 MiB. |

Downloads have five-second execution/write bounds and explicit truncation where applicable. Audit pages use a captured high-water mark and continuation cursor so concurrent appends cannot change a page sequence. A resumed audit download returns only surviving events after its bookmark.
If a collector falls behind the [audit retention window]({{ '/Configuration/#audit-log-retention' | relative_url }}),
it can miss deleted events without a warning. Schedule collection well within
the window and monitor the last successful checkpoint. These bounded exports
omit payloads and cannot replace a database backup. Keep administrative ingress private.

## Diagnose Without Inventing State

Follow [Operations Runbook]({{ '/Operations-Runbook/' | relative_url }}) for incidents. Use authorized trace/conflict views for individual Evidence, and use [Evaluation]({{ '/Evaluation/' | relative_url }}) for retrieval-quality comparisons. A healthy scrape does not prove the PostgreSQL diagnostic sink or every derived projection is healthy.
