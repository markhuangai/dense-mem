# Deployment examples

Run commands below from the repository root with a private `.env` file. The
[root quickstart](../README.md#quickstart) covers a fresh local installation;
the [setup guide](https://markhuang.ai/docs/dense-mem/guides/quick-start) explains
setup, client connection, and a first memory workflow.

## Choose an example

| File | Use |
| --- | --- |
| [docker-compose.base.yml](docker-compose.base.yml) | Local PostgreSQL + pgvector and one server, with loopback listeners |
| [docker-compose.expert.yml](docker-compose.expert.yml) | Operator-managed deployment and optional Redis coordination |
| [docker-compose.telemetry.yml](docker-compose.telemetry.yml) | Optional Prometheus collection on the base stack |
| [docker-compose.grafana.yml](docker-compose.grafana.yml) | Provisioned Grafana dashboards; follow the [Grafana guide](grafana/README.md) |
| [docker-compose.demo.yml](docker-compose.demo.yml) | Disposable hosted-demo deployment |

Use matching application images and example files from the same release. Keep
the exported `DENSE_MEM_IMAGE` pin for subsequent starts. Required base-stack
settings are `POSTGRES_PASSWORD`, `CONTROL_PORTAL_TOKEN`, `AI_API_KEY`, and
`AI_VERIFIER_MODEL`; [the template](.env.example) contains the remaining options.

## Provider and local-model setup

The base example supplies OpenAI embedding defaults. Change the embedding
endpoint, model, and dimensions together when selecting another provider.
Use `AI_REMEMBER_MODEL` to override `AI_VERIFIER_MODEL` for Remember and session
ingestion.
The [Configuration](https://markhuang.ai/docs/dense-mem/guides/configuration)
page owns setting meanings and bounds, including optional typed decisions.

For Ollama on the Docker host, use the OpenAI-compatible endpoint
`http://host.docker.internal:11434/v1`, supply the provider-required API-key
value, select installed embedding/chat models, and set the embedding dimensions.
The base Compose file includes the Linux host-gateway mapping. See
[Public HTTPS And Redis](https://markhuang.ai/docs/dense-mem/guides/public-https-and-redis)
before adding public ingress or multiple instances.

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
