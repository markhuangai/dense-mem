# Deployment examples

Start with the [quickstart](../README.md#quickstart). Run the commands below
from its private deployment directory, with the same image tag and database
password available to Compose. Keep private files outside Git and the build context.

## Choose an example

| File | Use |
| --- | --- |
| [config.example.yaml](config.example.yaml) | Copy to `config.yaml` and enter your application settings |
| [docker-compose.config-v2.yml](docker-compose.config-v2.yml) | Copy to `compose.yaml` for PostgreSQL, pgvector and a loopback-only server |
| [docker-compose.telemetry.yml](docker-compose.telemetry.yml) | Optional Prometheus overlay |
| [docker-compose.grafana.yml](docker-compose.grafana.yml) | [Private dashboards](grafana/README.md) |

The base and expert Compose examples still forward an explicit
`MEMORY_AUTO_WRITE_CONFIDENCE_THRESHOLD` from the shell or an environment file.
You can omit it. The setting has no effect on which memories are written.

## YAML startup configuration

The Compose file mounts `config.yaml` read-only and selects it with
`DENSE_MEM_CONFIG_FILE`. Use a matching image built from this revision.
Compose provisions PostgreSQL separately. Keep the original `postgres.password`
file private and restore the same Compose inputs in each new shell. Never
print the configuration or a rendered manifest.

Only trusted operators should be able to change the file. A changed endpoint
can receive a previously configured credential. On Linux with ordinary Docker
UID mapping and POSIX ACLs, grant the service user read access as follows.

```bash
chmod 600 postgres.password config.yaml
export POSTGRES_PASSWORD="$(cat postgres.password)"
uid=$(docker compose run --rm --no-deps --entrypoint id server -u)
setfacl -m "u:$uid:r" config.yaml
docker compose run --rm --no-deps --entrypoint sh server -ec 'test -r /etc/dense-mem/config.yaml'
```

For other UID mappings, grant equivalent read access and verify it with the
last command. After editing, reapply permissions and recreate the server.
Use the same ordered list of Compose files for validation, startup, key
rotation and rollback. In Bash, start with the list below and add one
`-f filename` pair for every active override. Omit `-f provider-secret.yaml`
if you use only the base file. Include any proxy, database, monitoring and
exporter files in their original order. Restore the list in each new shell.
Omitting a file can remove a credential mount when Compose recreates the
server. For telemetry deployments, follow the
[monitoring steps](grafana/README.md#start-grafana) for scrape token changes
and rollbacks.

```bash
compose_files=(-f compose.yaml -f provider-secret.yaml)
docker compose "${compose_files[@]}" config --quiet
docker compose "${compose_files[@]}" up -d --no-deps --force-recreate --wait server
curl -fsS http://127.0.0.1:8080/ready
```

Before an update, back up the working deployment files securely. Check the
database target, endpoint and credential pairs, embedding model and dimensions.
At INFO, `config.resolved` reports the database connection mode and verifier
concurrency. For startup failures, inspect `config.rejected` on stderr.
To roll back a configuration edit, restore the previous private YAML on the
same compatible image, restore its matching override list and repeat the steps above. Keep the database volume.

## Provider and local-model setup

The example uses OpenAI embeddings. Change `ai.embedding.api_url`, `model`,
and `dimensions` together. Set `ai.embedding.omit_dimensions` to `true` only for
a fixed-width endpoint that rejects the dimensions parameter. Verify its native
width. Equal widths do not guarantee compatible vectors. Preserve the embedding
contract on existing indexes. Set `ai.remember.model` to override
`ai.verifier.model` for Remember and session ingestion.

Decisions are disabled by default. Configure [ai.decision](https://markhuang.ai/docs/dense-mem/guides/configuration#typed-decision-providers)
for OpenAI, TypeSafe Jev, Gemini or Microsoft-Decision-1.1. Set
`ai.decision.api_url` to the direct base or an approved compatible HTTPS
gateway and supply its key. Microsoft requires HTTPS and the deployment name.
For direct Foundry access from Azure, set `ai.decision.auth_mode` to
`managed_identity` and clear both `api_key` and `api_key_file` to use the
host’s system-assigned identity. Review
**Administration → Service settings → Model decisions** first. Task preferences
apply to every team, default on and survive provider changes. Use synthetic
data on an isolated server for a Recall-only trial. Recreate the server after
changing its YAML file and verify the effective model and token budgets.
A successful Recall can still report `decision_reranking_unavailable` when the
provider failed. Confirm `decision.policy.completed` with `apply_relevance_scores`
in the corresponding operator logs.

Evidence-led follow-up searches are off by default. In the private Control
Portal, open **Administration → Service settings → Recall → Multi-hop Recall**.
Review and save the change. It applies to the next Recall on every replica
without a restart; an in-flight request keeps its starting setting. One Recall
may use up to two assessments and two targeted searches before returning
Evidence. A configured Decision provider
assesses even with reranking off; otherwise the server uses its Remember model
(with the usual verifier fallback). A broken enabled Decision route does not
switch to generation. Turning the setting off restores ordinary retrieval and
does not change stored data.

For mounted credentials, set `ai.embedding.api_key_file`,
`ai.verifier.api_key_file` or `ai.decision.api_key_file` and omit that role's
`api_key`. Each file holds one nonempty credential, up to 8192 bytes, with an
optional final LF or CRLF and no surrounding whitespace. Each process reads
the file once at startup. An explicit verifier URL needs its own credential;
decisions never inherit another role's key. Disabled decisions ignore their file.

For example, set `ai.embedding.api_key_file` to `/run/secrets/model_api_key`
in `config.yaml`. Save this Compose override as `provider-secret.yaml` alongside
`compose.yaml`. Supply the credential at the indicated private path and grant
the service user read access.

```yaml
services:
  server:
    secrets:
      - model_api_key
secrets:
  model_api_key:
    file: ./private/model-api-key
```

```bash
# Include any other active overrides in deployment order.
compose_files=(-f compose.yaml -f provider-secret.yaml)
docker compose "${compose_files[@]}" config --quiet
docker compose "${compose_files[@]}" up -d --wait
```

After rotating a file, reapply its permissions and recreate the container to
refresh the mount. Keep the same Compose files for later commands.

```bash
docker compose "${compose_files[@]}" up -d --force-recreate --no-deps --wait server
```

For Ollama on the Docker host, use the OpenAI-compatible endpoint
`http://host.docker.internal:11434/v1`, supply the provider-required API-key
value, select installed embedding/chat models, and set the embedding dimensions.
The quickstart Compose file includes the Linux host-gateway mapping. See
[Public HTTPS And Redis](https://markhuang.ai/docs/dense-mem/guides/public-https-and-redis)
before adding public ingress or multiple instances.

## Structured gateway credentials

Set `ai.verifier.api_url` and a separate verifier credential. Set
`ai.verifier.headers_file` to `/run/secrets/verifier_headers`. The file is a JSON
object such as `{"Helicone-Auth":"Bearer synthetic-example"}`; supply your own
private credential file outside the repository. It is read once at startup,
limited to 16 headers and 8192 bytes, and never applies to embeddings or typed
decisions. Authorization and transport, proxy, cookie, forwarding, and route
override headers are reserved. Operators own the meaning of custom credential
names at their gateway. Configured gateway credentials disable redirects.

Add a private Compose override for the server (replace the
source path):

```yaml
services:
  server:
    secrets:
      - verifier_headers
secrets:
  verifier_headers:
    file: /absolute/private/verifier-headers.json
```

Include the override after `compose.yaml` using `-f`. Compose mounts the secret
read-only at `/run/secrets/verifier_headers`.

## Telemetry and Grafana

Set `telemetry.enabled` to `true` in `config.yaml` and supply a private
`telemetry.scrape_token`. Follow the [Grafana guide](grafana/README.md#start-grafana)
to give Prometheus the same token and start the overlays. Grafana reads
Prometheus directly. Dense-Mem publishes protected metrics independently.

Before upgrading to a build containing [#1190](https://github.com/markhuangai/dense-mem/issues/1190),
remove `prometheus_url`, `prometheus_job` and `query_timeout_seconds` under
`telemetry` from server YAML, even if blank or disabled. The old environment
variables are ignored. Check your image version separately from the examples.

Prometheus and Grafana bind to loopback at ports 9090 and 3000. The
[Grafana guide](grafana/README.md) owns dashboard provisioning, exporters,
metric interpretation, and credential-handling instructions. The
[Telemetry](https://markhuang.ai/docs/dense-mem/guides/telemetry) page explains
observation and troubleshooting workflows.

## Startup and operations

```bash
docker compose ps
docker compose logs --no-color server
curl -fsS http://127.0.0.1:8080/ready
```

Settle transfers and stop running instances before the [offline upgrade](../migrations/postgres/README.md). The server applies pending migrations before serving. Existing databases need
the backup and compatibility checks in the
[Operations Runbook](https://markhuang.ai/docs/dense-mem/guides/operations-runbook).
Before upgrading from separate SSO and MCP public URLs, verify a backup, drain
public traffic and check both saved values on the old version. Preserve the
original valid MCP issuer through migration. On the new version, confirm the
merged value in **Settings → SSO runtime → Public base URL**. Clients connect at
`<base>/mcp`. Follow the [public URL upgrade procedure](https://markhuang.ai/docs/dense-mem/guides/configuration#h-base-path-upgrade-check).
The control portal stays private. Use the
[portals guide](https://markhuang.ai/docs/dense-mem/guides/portals-and-api-keys)
for team/credential administration and the
[logging reference](https://markhuang.ai/docs/dense-mem/guides/telemetry#h-operation-logs-and-protected-captures)
for diagnostics.

The quickstart template gives only Dense-Mem a
`stop_grace_period: 60s` maximum before forced termination; clean exits can
finish sooner and completion is not guaranteed. Copied deployment files keep
their old settings until updated and recreated. An explicit command timeout
or later Compose override can shorten the allowance. See
[Routine Maintenance And Shutdown](https://markhuang.ai/docs/dense-mem/guides/operations-runbook#h-routine-maintenance-and-shutdown)
for effective-configuration checks and shutdown diagnosis.

## Mounted PostgreSQL connection string

For an external writable primary, set `postgres.dsn_file` to
`/run/secrets/postgres_dsn` in `config.yaml`. Add the following to your
server's Compose stack. Mount any required CA certificates separately.

```yaml
services:
  server:
    secrets:
      - postgres_dsn
secrets:
  postgres_dsn:
    file: ./secrets/postgres-dsn
```

Keep the source file private, out of Git, and readable by the container's server
user. Read-only mounts and symlinked secret files are supported. The connection
string must be at most 8,192 bytes, matching the existing operational credential
protection limit, plus an optional trailing LF or CRLF (8,194 raw bytes maximum).
It must contain one nonempty connection-string line; other bytes, including
significant spaces in pgx keyword values, are preserved. Set the connection's TLS parameters
for your PostgreSQL deployment; file input adds no TLS defaults.

Do not set both `postgres.dsn` and `postgres.dsn_file`. A selected file that is
unavailable, empty, oversized, or invalid stops startup instead of falling back
to component settings. The file is read during configuration loading at startup;
restart the server after changing it. Explicit operator-resolved DSN overrides
retain precedence. The resolved DSN and password use the existing credential
protection in server diagnostics.

The DSN selects the server's target. It does not reconfigure the bundled
PostgreSQL container.

## PostgreSQL tuning

The Compose `postgres` service sets `shared_buffers`, `effective_cache_size`,
`work_mem`, `maintenance_work_mem`, `shared_preload_libraries`, and its shared
memory size from `POSTGRES_SHARED_BUFFERS`, `POSTGRES_EFFECTIVE_CACHE_SIZE`,
`POSTGRES_WORK_MEM`, `POSTGRES_MAINTENANCE_WORK_MEM`,
`POSTGRES_SHARED_PRELOAD_LIBRARIES`, and `POSTGRES_SHM_SIZE`. The defaults suit
a small host. Size them for the memory available to PostgreSQL.
Keep `POSTGRES_SHM_SIZE` at least as large as the shared memory parallel
queries need, and recreate the container after a change:

```bash
docker compose up -d --force-recreate postgres
```

`pg_stat_statements` is preloaded by default. To read its statistics, create
the extension once as the database superuser; the server's migrations cannot,
because restricted deployments migrate as a non-superuser and the extension is
not trusted:

```bash
docker compose exec postgres \
  sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements;"'
```

The [PostgreSQL and pgvector](https://markhuang.ai/docs/dense-mem/guides/configuration#h-postgresql-and-pgvector)
settings and the [Operations Runbook](https://markhuang.ai/docs/dense-mem/guides/operations-runbook)
own the full tuning and diagnosis guidance.

When changing an example, update this guide and its canonical documentation
in the same feature delivery. Keep generated data and credentials out of Git.

## Knowledge portal behind a path prefix

Set `app.user_portal_base_path` to `/lab` in `config.yaml` and recreate the
server to serve the production Knowledge app externally at `/lab/ui`.
Use an absolute path with unreserved segments, no dot or empty segments, and
no trailing slash. Empty and `/` retain the existing root deployment.
The setting is trusted startup configuration; forwarded headers cannot override it.

```mermaid
flowchart LR
 Browser -->|/lab/ui and /lab/oauth| Proxy
 Proxy -->|strip /lab| PublicServer
 PublicServer -->|assets, API, login callback| Browser
 Operator -->|separate private ingress| Control
```

The proxy must strip `/lab` from ordinary inbound paths and preserve query
strings. Keep standards-defined `/.well-known/` discovery routing at the origin
root, including its issuer suffix; do not prepend `/lab` to those metadata
paths. Keep the Control listener on its existing separate private ingress.
A `/lab/control/...` route on the public listener does not expose Control.

Set `PUBLIC_BASE_URL` to `https://memory.example/lab` in Control for employee
sign-in and built-in OAuth. The callback is `/lab/ui/api/sso/callback` and
the MCP endpoint is `/lab/mcp`. A different public path blocks SSO login
and consent. Control shows a warning and the protected diagnostic names both
settings. Team-key consent still works at a valid built-in issuer. Company providers authenticate the browser.
Reconnect direct company-token clients through Dense-Mem.

Remembered-key cookies use `/lab/ui`; shared SSO cookies use `/lab`. Their
names have a deterministic mount suffix, and the OAuth browser binding retains
its narrower `/lab/oauth/requests/<request-id>` path. Changing the mount starts
a separate browser session. Legacy root cookies and root session-storage keys
are ignored by the prefixed portal. Scoped logout expires the current mount's
browser cookies and attempts best-effort server-side SSO session revocation.
The `signed_out` response carries the cookie-expiry headers even if server-side
session deletion fails. An old root cookie cannot sign that portal back in;
root deployments and other mounts
retain their own sessions. Sign out from the old portal before retiring it to
clear its browser cookies and attempt revocation of its SSO session.

## ZITADEL membership verification

MCP connections renew automatically when Dense-Mem can verify current SSO access.
For direct ZITADEL project roles, configure the provider's membership source and
supply a separate read-only service account to the server container.

```yaml
services:
  server:
    environment:
      DENSE_MEM_ZITADEL_CORPORATE_ISSUER: https://identity.example.com
      DENSE_MEM_ZITADEL_CORPORATE_CLIENT_ID: ${ZITADEL_READER_CLIENT_ID}
      DENSE_MEM_ZITADEL_CORPORATE_CLIENT_SECRET: ${ZITADEL_READER_CLIENT_SECRET}
```

Use `CORPORATE` as the service credential alias in Identity & access. Recreate the
server container after changing the ZITADEL service credentials. Configure the project and owning
organization, then reconnect existing MCP clients once. Keep browser credentials
separate. See the [SSO guide](https://markhuang.ai/docs/dense-mem/guides/user-portal-sso)
for permissions, supported role assignments, expiry and recovery.

Upgrade with previous server writers stopped. The migration invalidates old
machine-backed cache entries and introduces ordered publication of entitlement
checks. Do not run an older server against configured new membership sources.
Recover by rolling forward or clearing the source through Control and signing in
again. The migration cannot be rolled back after activation.

Background group endpoints must receive the employee's subject in a complete
`{subject}` path segment or query value. Static and `/me` endpoints keep an
interactive expiry cap. Dense-Mem warns when such a source cannot verify the
employee using machine credentials.
