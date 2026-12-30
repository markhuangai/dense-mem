# Grafana dashboards

These dashboards are for private Dense-Mem operators. The overview shows
system health. Canonical lifecycle detail is grouped in the Remember and Evidence
view; team and credential usage has its own private view.

## Start Grafana

From the matching source checkout, copy the monitoring files into the
[private deployment directory](../README.md#yaml-startup-configuration).
The commands include the optional exporter files without starting exporters.
Use a fresh monitoring directory. Grant container users read access only to
the shipped, non-secret scrape configurations, provisioning and dashboards.
Keep the deployment directory, `config.yaml` and credential files private.

```bash
(
  set -e
  dest=../dense-mem-local
  test -f "$dest/compose.yaml"
  cp examples/docker-compose.telemetry.yml examples/docker-compose.grafana.yml \
    examples/docker-compose.telemetry-exporters.yml \
    examples/docker-compose.telemetry-redis-exporter.yml "$dest/"
  install -m 644 examples/prometheus.yml examples/prometheus.exporters.yml \
    examples/prometheus.exporters.redis.yml "$dest/"
  mkdir "$dest/grafana"
  cp -R examples/grafana/provisioning examples/grafana/dashboards "$dest/grafana/"
  chmod -R a+rX "$dest/grafana"
)
```

After the copy succeeds, return to the private directory and restore the
quickstart Compose inputs. Configure [telemetry](../README.md#telemetry-and-grafana)
in `config.yaml`. Supply the matching scrape token to the Prometheus Compose
secret and a separate strong Grafana administrator password through your
deployment secret manager. The overlay expects `TELEMETRY_SCRAPE_TOKEN` and
`GRAFANA_ADMIN_PASSWORD` for those services.

Keep every active server override in the Bash array below, in deployment
order. This example includes a mounted provider key. Remove the
`-f provider-secret.yaml` pair if unused. Include any proxy or database
overrides and append the optional exporter files when enabled. Reuse the
complete list for subsequent edits and rollbacks.

```bash
compose_files=(-f compose.yaml -f provider-secret.yaml
  -f docker-compose.telemetry.yml -f docker-compose.grafana.yml)
docker compose "${compose_files[@]}" config --quiet
docker compose "${compose_files[@]}" up -d --wait
```

When rotating or rolling back `telemetry.scrape_token`, update the Prometheus
Compose secret to the same value and restore the server’s file access.
Use the same Compose files, including any exporter overlays, and replace
`up -d --wait` above with `up -d --force-recreate --wait server prometheus`.
After startup or a token change, check [Prometheus targets](http://127.0.0.1:9090/targets)
for a fresh successful scrape of `server:8090` under `dense-mem`. Server
readiness alone cannot confirm that Prometheus can authenticate.

Open Grafana at `http://127.0.0.1:3000` and sign in with the configured
`GRAFANA_ADMIN_USER` (default `admin`) and `GRAFANA_ADMIN_PASSWORD`. Anonymous
access and sign-up are disabled. Prometheus and Grafana ports bind to loopback.
The Compose secret supplies the admin password to Grafana.

The provisioning files create a Prometheus datasource and load all checked-in
dashboards. Grafana creates the datasource UID locally; dashboards select a
Prometheus datasource variable and contain no deployment credentials or fixed
datasource UIDs. To import manually, select a Prometheus datasource when Grafana
asks, then choose the `job` variable matching the scrape configuration.

## Dashboards and parity

| Dashboard | Measures |
| --- | --- |
| Dense-Mem Overview | Scrape and collector health, HTTP and MCP failures, Remember failures, tail latency, read-stage backlog and pricing completeness. |
| Dense-Mem AI and Recall | Provider, assessor, recall and feedback signals, plus AI usage by feature, model, token source and pricing status. |
| Dense-Mem Remember and Evidence | Remember calls, attempts, phase outcomes and durations, MCP outcomes, durable Evidence intake results, and Topic maintenance batch outcomes and slow lock waits. |
| Dense-Mem Team and Credential Usage | Requests, errors, MCP outcomes, provider attempts, tokens and estimated cost by team, credential ID and protected credential name. |
| Dense-Mem Performance and Dependencies | Read-stage p50/p95/p99, SQL and item volume, Remember phases, provider latency, HTTP transport detail, process health and optional dependency exporters. |

Select a window for `Rolling totals` to set the period for counts and ledger
gauges. Use the time picker for the plotted range. For a team's HTTP rate,
open **Team and Credential Usage**, choose the team and read **Team request
rate** by attribution. The credential selector filters **Requests by
credential**. It does not narrow the team rate.

In builds containing [#1190](https://github.com/markhuangai/dense-mem/issues/1190),
move scripts off `GET /control/api/telemetry`. Query your private Prometheus
endpoint using monitoring credentials and the panel expression for the
required window. Resolve Grafana variables first. Restrict datasource access
to authorized operators. Dashboard filters cannot enforce team isolation.
Control retains last-hour summaries, searchable logs and private diagnostics.
The `Parity` labels identify existing measures in the dashboard definitions.

Dashboard definitions live in `generate_dashboards.mjs`; regenerate the checked
in Grafana JSON from the source checkout after editing those definitions:

```bash
node examples/grafana/generate_dashboards.mjs
```

Several counter and histogram queries include a new series' first observed
sample when the preceding window has none. Range panels use Grafana's
scrape-safe rate interval. Durable Remember
attempt measures use windowed ledger gauges. Gauge queries group away the
replica dimension with `max`; applying counter `rate` or `increase` to these
gauges would count the same canonical rows multiple times. Provider usage that
was not reported, missing pricing, absent host feedback, scrape failure, and
ledger collection failure remain distinct from a real zero. The ledger health
panel must be healthy before ledger values are treated as current.

The new `densemem_usage_*` families retain authenticated credential IDs.
`densemem_usage_credential_last_observed_timestamp_seconds` provides a
protected display name for the same team/profile/credential tuple. If the name
is absent or cannot be protected, the usage table displays `unavailable` and
the ID remains visible. Requests without a credential and team background work
have explicit attribution labels. These series begin at deployment and cannot
retroactively divide old owner-level totals among several credentials.
The retained private `/control/api/metrics` reader now returns credential
rows from new 30-day credential buckets; its `credential_id` query filter also
scopes system, team and route totals to that credential. Historical owner
buckets still contribute to unfiltered system/team/route totals but do not
appear as falsely named keys. Credential bucket writes share the existing
flush transaction and retry ID with owner totals.
Prometheus `increase` values are scrape estimates, not billing ledger totals.
Unpriced operations stay visible separately from estimated cost.

The embedding request and latency panels count attempted chunks and retries,
including capacity waits, across Remember, session intake, search reconciliation,
recall queries and Topic embedding backfill. Errors count terminal failures and
deadlines. Feature provider attempts count dispatched provider requests; Remember
and session intake also appear under Remember phase outcomes. Before 2026-08-31 each
embedding failure was written under two codes, so older series would
double-count; the default 30-day retention makes this moot. Panels named
"Verifier" measure the structured LLM provider component that every structured
AI operation uses.

The Topic maintenance row counts batches by stage and outcome. `failed` means
the batch's turn returned an error, including a batch with one rejected item; it
does not mean the run failed. `interrupted` means a pause, disablement, a closed
window or shutdown stopped the batch. Only lock waits of one second or more are
recorded, matching the lock-wait log, so the row shows counts rather than
percentiles.

Telemetry pricing retains the three existing default-model rates. The
`Additional model prices (JSON)` control setting accepts up to 32 exact
component/model rates, for example:

```json
[
  {"component":"verifier","model":"alternate-chat-model","input_usd_per_million_tokens":1.25,"output_usd_per_million_tokens":5},
  {"component":"embedding","model":"alternate-embedding-model","input_usd_per_million_tokens":0.13}
]
```

The model named by an observation must match its configured default model or
an additional entry. A different or incomplete model rate remains unpriced;
zero is a valid explicit rate. An exact additional entry takes precedence over
the default rate for the same model. Set prices to your provider's current
contract.

Set the `Control portal URL` textbox variable to the private control portal
base URL, including scheme and port, for example `http://127.0.0.1:8090`.
On the Usage or Performance dashboard, open **Team diagnostic links** and
select a concrete team row. Its two data links open protected Remember history
and operation logs for that row's `team_id`. The table includes only UUID team
IDs observed in HTTP usage metrics; an inactive or unobserved team has no row.
The default `All` filter does not create a portal link, and aggregate panels
have no team destination. The portal accepts scoped `team_id`, `remember_view`,
`attempt_id`, and `invocation_id` links; detail is loaded only when selected.
Prometheus series do not contain individual request IDs, so the row link opens
the team's diagnostic list rather than a specific invocation. The portal still
enforces the signed-in operator's team access.

Overview severity defaults are green/yellow/red at 0/1/5 percent HTTP errors
and at 0/500/1500 ms p95 HTTP or read-stage latency. Scrape and collector
status displays **HEALTHY** or **FAILED**. Remember and MCP failures and
unpriced AI operations warn at 1 and turn red at 10 in the rolling window.
These are operational starting points, not service objectives. Thresholds are
editable in Grafana; update `generate_dashboards.mjs` for a durable provisioned
default. A colored zero on a failure card requires observed calls in the
window. The overview p95 cards need at least 20 observations; adjacent count
cards show volume. Missing data, insufficient samples, an absent exporter,
missing provider usage, and absent feedback display **No data**, never a green
zero. The dependency health cards show **FAILED** when a configured exporter
target or its dependency fails, and **No data** when no matching target exists.
Every dashboard links to the other four.

Go runtime and process collectors are included on the private Dense-Mem scrape.
PostgreSQL, Redis, and host panels require exporters on the same private
Prometheus network. Configure them as separate `postgres`, `redis`, and `node`
scrape jobs, or change the dashboard job variables to their actual names.
Give the PostgreSQL exporter a read-only monitoring role and supply its
password through a secret file; keep exporter ports off public interfaces.
Redis and node exporters are optional for deployments that do not run Redis or
control the host. These panels remain no-data until their exporter is present.

For the example Compose stack, create a dedicated PostgreSQL user with
`pg_monitor` and database connect rights, then set
`POSTGRES_EXPORTER_USER` and `POSTGRES_EXPORTER_PASSWORD` in the operator
environment. In the private directory, add
`-f docker-compose.telemetry-exporters.yml` after the
telemetry overlay. It mounts `prometheus.exporters.yml` and starts
private PostgreSQL and host exporters without published ports. The node
exporter reads the host root filesystem through a read-only mount and joins the
host PID namespace; use it only on a host you intend to monitor. If your stack includes
a `redis` service on the private network, supply `REDIS_PASSWORD` and add
`-f docker-compose.telemetry-redis-exporter.yml` after the exporter
overlay. Its password also enters through a Compose secret, and it switches
Prometheus to `prometheus.exporters.redis.yml` so Redis is scraped
only when the service exists. The pinned exporter tags
and documented password-file options were checked against their published
images and upstream documentation.

The release migration rehearsal refreshes the shared staging database from a
production copy. Its Actions summary now records the UTC start, restore and
rehearsal times and warns that staging-only Remember history and test records
are replaced. Keep staging-only diagnostics outside that database if they must
survive a rehearsal.

## Find a slow MCP call

On **Dense-Mem Performance and Dependencies**, select **MCP tool** and compare
p50, p95 and p99 with **MCP tool calls** for the same outcome. The timer starts
at SDK handler entry and ends when the tool result is ready. Use the HTTP row
for transport latency. A missing series means no samples were observed.

Select **MCP stage** to compare p95 with execution counts. Each retry and each
memory-space read can contribute a sample. For Recall, also select
**Read operation → evidence_recall** for SQL, fusion and hydration. Stages can
overlap or include other stages. Never add percentiles to estimate a call.

For one slow request, locate the DEBUG console event `mcp_tool_timing` by
trusted actor, correlation ID and time. Open its `trace_id` in your configured
OTLP trace viewer when trace export is enabled. Inspect `omitted` and exporter
health before interpreting a missing child. The Compose dashboards query
Prometheus. They do not provision trace storage.
