# Deployment examples

Run commands below from the repository root with a private `.env` file. The
[root quickstart](../README.md#quickstart) covers a fresh local installation;
the [setup guide](https://markhuang.ai/docs/dense-mem/guides/quick-start) explains
setup, client connection, and a first memory workflow.

## Choose an example

| File | Use |
| --- | --- |
| [docker-compose.base.yml](docker-compose.base.yml) | Local PostgreSQL + pgvector and one server, with loopback listeners |
| [docker-compose.config-v2.yml](docker-compose.config-v2.yml) | [Opt in to YAML](#yaml-startup-configuration) with a compatible image |
| [docker-compose.expert.yml](docker-compose.expert.yml) | Operator-managed deployment and optional Redis coordination |
| [docker-compose.telemetry.yml](docker-compose.telemetry.yml) | Optional Prometheus collection on the base stack |
| [docker-compose.grafana.yml](docker-compose.grafana.yml) | Provisioned Grafana dashboards; follow the [Grafana guide](grafana/README.md) |
| [docker-compose.demo.yml](docker-compose.demo.yml) | Disposable hosted-demo deployment |

Use matching application images and example files from the same release. Keep
the exported `DENSE_MEM_IMAGE` pin for subsequent starts. Required base-stack
settings are `POSTGRES_PASSWORD`, `CONTROL_PORTAL_TOKEN`, `AI_API_KEY` (or `AI_API_KEY_FILE`), and
`AI_VERIFIER_MODEL`; [the template](.env.example) contains the remaining options.

## Provider and local-model setup

The base example supplies OpenAI embedding defaults. Change the embedding
endpoint, model, and dimensions together when selecting another provider.
Set `AI_API_EMBEDDING_OMIT_DIMENSIONS=true` only when the endpoint rejects the
optional `dimensions` request field and `AI_API_EMBEDDING_DIMENSIONS` matches
the provider model's documented native width. The default is false; response
width validation still applies. Do not switch embedding models under an existing
index or assume equal widths imply compatible vectors.
Use `AI_REMEMBER_MODEL` to override `AI_VERIFIER_MODEL` for Remember and session
ingestion.
The [Configuration](https://markhuang.ai/docs/dense-mem/guides/configuration)
page owns setting meanings and bounds, including [typed decisions](https://markhuang.ai/docs/dense-mem/guides/configuration#typed-decision-providers).

Decisions are disabled by default. Set the independent `AI_DECISION_*` values
in the [template](.env.example) for OpenAI, TypeSafe Jev or Gemini. Review
**Administration → Service settings → Model decisions** first. Task preferences
apply to every team, default on and survive provider changes. Use synthetic
data on an isolated server for a Recall-only trial. Recreate the server after
changing its environment and verify the effective model and token budgets.
A successful Recall can still report `decision_reranking_unavailable` when the
provider failed. Confirm `decision.policy.completed` with `apply_relevance_scores`
in the corresponding operator logs.

For mounted credentials, use the matching `AI_API_KEY_FILE`,
`AI_VERIFIER_API_KEY_FILE`, or `AI_DECISION_API_KEY_FILE` instead of its direct
value. Each file holds one nonempty credential, up to 8192 bytes, with an
optional final LF or CRLF and no surrounding whitespace. Each process reads
the file once at startup. An explicit verifier URL needs its own credential;
decisions never inherit another role's key. Disabled decisions ignore their file.

Copy this override to `examples/docker-compose.provider-secret.yml` and replace
the host filename with your operator-provided credential file. Compose resolves
this relative filename from `examples/`. Grant read access to the container's
unprivileged `densemem` user on the host file; file-backed Compose secrets use
bind mounts, so host ownership and permissions apply. Do not commit the file.

```yaml
services:
  server:
    environment:
      AI_API_KEY: ""
      AI_API_KEY_FILE: /run/secrets/model_api_key
    secrets:
      - model_api_key
secrets:
  model_api_key:
    file: ./private/model-api-key
```

```bash
docker compose --env-file .env -f examples/docker-compose.base.yml \
  -f examples/docker-compose.provider-secret.yml config --quiet
docker compose --env-file .env -f examples/docker-compose.base.yml \
  -f examples/docker-compose.provider-secret.yml up -d
```

After rotating the host credential file, recreate only the application service
with the same environment, image pin, and Compose files. Atomic file replacement
can leave an existing single-file mount attached to the old inode, so starting
a new process inside that container may still read the old credential. For base:

```bash
docker compose --env-file .env -f examples/docker-compose.base.yml \
  -f examples/docker-compose.provider-secret.yml up -d --force-recreate --no-deps server
```

For expert, replace the base file with `examples/docker-compose.expert.yml` and
keep `server`. For demo, use `examples/docker-compose.demo.yml` and change both
the override service and the command target to `demo`. Add separately named secrets
for an explicit verifier or enabled decisions. Conflicting sources or malformed
files fail startup with the variable name and corrective action.

For Ollama on the Docker host, use the OpenAI-compatible endpoint
`http://host.docker.internal:11434/v1`, supply the provider-required API-key
value, select installed embedding/chat models, and set the embedding dimensions.
The base Compose file includes the Linux host-gateway mapping. See
[Public HTTPS And Redis](https://markhuang.ai/docs/dense-mem/guides/public-https-and-redis)
before adding public ingress or multiple instances.

## Structured gateway credentials

On revisions that support `AI_VERIFIER_HEADERS_FILE`, set an explicit
`AI_VERIFIER_API_URL` and `AI_VERIFIER_API_KEY`, then set
`AI_VERIFIER_HEADERS_FILE=/run/secrets/verifier_headers`. The file is a JSON
object such as `{"Helicone-Auth":"Bearer synthetic-example"}`; supply your own
private credential file outside the repository. It is read once at startup,
limited to 16 headers and 8192 bytes, and never applies to embeddings or typed
decisions. Authorization and transport, proxy, cookie, forwarding, and route
override headers are reserved. Operators own the meaning of custom credential
names at their gateway. Configured gateway credentials disable redirects.

Add a private Compose override for the base or expert example (replace the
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

For the demo example, replace the service key `server` with `demo`. Include the
override after the corresponding example using `-f`. Compose mounts the
secret read-only at `/run/secrets/verifier_headers`; unconfigured users need no
mount. Use matching application and example revisions; released images predating
this setting do not support it.

## Telemetry and Grafana

Configure application settings, then generate private telemetry credentials:

```bash
export TELEMETRY_SCRAPE_TOKEN="$(openssl rand -hex 32)"
export GRAFANA_ADMIN_PASSWORD="$(openssl rand -hex 32)"
docker compose --env-file .env \
  -f examples/docker-compose.base.yml \
  -f examples/docker-compose.telemetry.yml \
  -f examples/docker-compose.grafana.yml \
  up -d
```

Prometheus and Grafana bind to loopback at ports 9090 and 3000. The
[Grafana guide](grafana/README.md) owns dashboard provisioning, exporters,
metric interpretation, and credential-handling instructions. The
[Telemetry](https://markhuang.ai/docs/dense-mem/guides/telemetry) page explains
observation and troubleshooting workflows.

## Startup and operations

```bash
docker compose --env-file .env -f examples/docker-compose.base.yml ps
docker compose --env-file .env -f examples/docker-compose.base.yml logs --no-color server
curl -fsS http://127.0.0.1:8080/ready
```

The server applies pending migrations before serving. Existing databases need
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

The base, expert, and demo templates give only Dense-Mem a
`stop_grace_period: 60s` maximum before forced termination; clean exits can
finish sooner and completion is not guaranteed. Copied deployment files keep
their old settings until updated and recreated. An explicit command timeout
or later Compose override can shorten the allowance. See
[Routine Maintenance And Shutdown](https://markhuang.ai/docs/dense-mem/guides/operations-runbook#h-routine-maintenance-and-shutdown)
for effective-configuration checks and shutdown diagnosis.

## Mounted PostgreSQL connection string

For a self-managed server using an existing PostgreSQL database with pgvector,
mount a file containing the full pgx connection string and set
`POSTGRES_DSN_FILE` to its container path. This minimal Compose service grants
only the server access to that secret; supply the other application settings
through your usual private configuration:

```yaml
services:
  server:
    image: ${DENSE_MEM_IMAGE:?Set a release image supporting POSTGRES_DSN_FILE}
    environment:
      POSTGRES_DSN_FILE: /run/secrets/postgres_dsn
      CONTROL_PORTAL_TOKEN: ${CONTROL_PORTAL_TOKEN:?required}
      AI_API_URL: ${AI_API_URL:?required}
      AI_API_KEY: ${AI_API_KEY:?required}
      AI_API_EMBEDDING_MODEL: ${AI_API_EMBEDDING_MODEL:?required}
      AI_API_EMBEDDING_DIMENSIONS: ${AI_API_EMBEDDING_DIMENSIONS:?required}
      AI_VERIFIER_MODEL: ${AI_VERIFIER_MODEL:?required}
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

Do not set both `POSTGRES_DSN` and `POSTGRES_DSN_FILE`. A selected file that is
unavailable, empty, oversized, or invalid stops startup instead of falling back
to component settings. The file is read during configuration loading at startup;
restart the server after changing it. Explicit operator-resolved DSN overrides
retain precedence. The resolved DSN and password use the existing credential
protection in server diagnostics.

The stock base and expert Compose examples use component environment settings
and a bundled `postgres` service with its own database configuration. Setting
`POSTGRES_DSN_FILE` on your host does not grant or mount the file into those
services. The standalone service above uses an existing external database; it
does not reconfigure the bundled database.

## PostgreSQL tuning

The Compose `postgres` service sets `shared_buffers`, `effective_cache_size`,
`work_mem`, `maintenance_work_mem`, `shared_preload_libraries`, and its shared
memory size from `POSTGRES_SHARED_BUFFERS`, `POSTGRES_EFFECTIVE_CACHE_SIZE`,
`POSTGRES_WORK_MEM`, `POSTGRES_MAINTENANCE_WORK_MEM`,
`POSTGRES_SHARED_PRELOAD_LIBRARIES`, and `POSTGRES_SHM_SIZE`. The defaults suit
a small host; [.env.example](.env.example) lists production starting values.
Keep `POSTGRES_SHM_SIZE` at least as large as the shared memory parallel
queries need, and recreate the container after a change:

```bash
docker compose --env-file .env -f examples/docker-compose.base.yml up -d --force-recreate postgres
```

`pg_stat_statements` is preloaded by default. To read its statistics, create
the extension once as the database superuser; the server's migrations cannot,
because restricted deployments migrate as a non-superuser and the extension is
not trusted:

```bash
docker compose --env-file .env -f examples/docker-compose.base.yml exec postgres \
  sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements;"'
```

The [PostgreSQL and pgvector](https://markhuang.ai/docs/dense-mem/guides/configuration#h-postgresql-and-pgvector)
settings and the [Operations Runbook](https://markhuang.ai/docs/dense-mem/guides/operations-runbook)
own the full tuning and diagnosis guidance.

When changing an example, update this guide and its canonical documentation
in the same feature delivery. Keep generated data and credentials out of Git.

## Knowledge portal behind a path prefix

Set `USER_PORTAL_BASE_PATH=/lab` in the server environment and recreate the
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

Set `PUBLIC_BASE_URL=https://memory.example/lab` in Control for employee
sign-in and built-in OAuth. The callback is `/lab/ui/api/sso/callback` and
the MCP endpoint is `/lab/mcp`. A different public path blocks SSO login
and consent. Control shows a warning and the protected diagnostic names both
settings. Team-key consent still works at a valid built-in issuer. An external
protected-resource provider continues to own OAuth when enabled.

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
server container after changing its environment credentials. Configure the project and owning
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

## YAML startup configuration

Use an image built from a revision that supports YAML. An older binary can
ignore the selector. Keep the release quickstart for older images.

### Fresh installation

Pin `DENSE_MEM_IMAGE` and set `POSTGRES_PASSWORD` in a private root
`.env`. Compose provisions PostgreSQL separately and forwards its connection
settings to the server. Keep the password in sync. The only optional application
fallbacks in this manifest are `CONTROL_PORTAL_TOKEN` and `AI_API_KEY`.
Supply both there or set the corresponding fields in the private copy.

```sh
umask 077
cp -n examples/config.example.yaml examples/config.yaml
chmod 600 .env examples/config.yaml
${EDITOR:-vi} examples/config.yaml
docker compose --env-file .env -f examples/docker-compose.config-v2.yml config --quiet
```

Give the image's non-root user read access before starting. For example, on
Linux with ordinary Docker UID mapping and POSIX ACLs, run the following.
Keep write access restricted to trusted operators. An endpoint change could
send an inherited key to another service.

```sh
yaml_stack() { docker compose --env-file .env -f examples/docker-compose.config-v2.yml "$@"; }
uid=$(yaml_stack run --rm --no-deps --entrypoint id server -u)
setfacl -m "u:$uid:r" examples/config.yaml
yaml_stack up -d --wait
curl -fsS http://127.0.0.1:8080/ready
```

Keep other private files and backups outside Git and the Docker build context.
Never print the YAML or a rendered manifest. After rotation reapply permissions,
run `yaml_stack up -d --no-deps --force-recreate --wait server` and check readiness.

### Migrate an existing base deployment

Back up the complete private inputs and manifest securely. First run a matching
YAML-capable image with the existing settings. Keep your project name, volume,
ports and Compose files. Add a private override next to the base file, for
example in your deployment directory outside the checkout.

```yaml
services:
  server:
    environment:
      DENSE_MEM_CONFIG_FILE: /etc/dense-mem/config.yaml
    volumes:
      - type: bind
        source: ./config.yaml
        target: /etc/dense-mem/config.yaml
        read_only: true
        bind:
          create_host_path: false
```

Start with a restricted `config.yaml` containing just `version: 2`. Grant read
access as above. Keep required base interpolations including the verifier model
and control token. Move one group at a time. Use your existing Compose invocation
and project flags in place of the example below.

```sh
base_stack() { docker compose --env-file .env -f docker-compose.base.yml "$@"; }
mixed_stack() { base_stack -f config.override.yml "$@"; }
mixed_stack config --quiet
mixed_stack up -d --no-deps --force-recreate --wait server
curl -fsS http://127.0.0.1:8080/ready
```

Before restarting verify the database target, endpoints, credentials, embedding
model and dimensions. A DSN still wins over components. Clear an inherited DSN
before changing to components. A direct key and its file cannot both be active.
At INFO check `config.resolved` for the winning keys, overrides, PostgreSQL mode
and verifier concurrency. Confirm the effective models in the control portal.
YAML wins per leaf, even for empty strings. Removing a leaf can reactivate a
stale credential. Remove duplicates when the manifest permits and account for
every forwarded variable before retiring a template.

To roll back restore the complete previous environment and manifest on the same
compatible image. Remove the selector and mount by omitting the override. Leave
PostgreSQL and its volume in place.

```sh
base_stack config --quiet
base_stack up -d --no-deps --force-recreate --wait server
curl -fsS http://127.0.0.1:8080/ready
```
