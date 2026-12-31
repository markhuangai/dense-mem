---
title: "Configuration"
permalink: "/Configuration/"
legacy_source: "Configuration.md"
workflows: ["deploy","storage"]
---

# Configuration

Use a private `config.yaml` for startup settings. Change runtime policy through the control portal. The [Quick Start]({{ '/Quick-Start/' | relative_url }}) builds a matching image and starts the stack.

## Kubernetes inputs

The [cloud references]({{ '/Cloud-Deployment-References/' | relative_url }}) use the chart's `settings` mapping for nonsecret [YAML v2 fields](https://github.com/markhuangai/dense-mem/blob/main/internal/config/yaml.go). The generated file sets root hosting, private Control and distributed coordination. An empty YAML field still overrides its environment value. Keep credential-backed fields absent.

| Source | Server input |
| --- | --- |
| ConfigMap, at most 64 KiB | `DENSE_MEM_CONFIG_FILE` for nonsecret settings, INFO by default |
| Runtime Secret files | `POSTGRES_DSN_FILE`, `AI_API_KEY_FILE` and optional verifier, Decision and header file variables |
| Runtime Secret environment | `CONTROL_PORTAL_TOKEN`, `REDIS_PASSWORD` and dedicated SSO client secret names |
| Separate metrics Secret | `TELEMETRY_SCRAPE_TOKEN` for all enabled telemetry and the optional authenticated ServiceMonitor |
| Existing CA ConfigMaps | PostgreSQL `sslrootcert` in the DSN and additional Redis roots in `SSL_CERT_DIR` |

Use one DSN or model key line up to 8192 bytes. Each header JSON object is limited to 16 entries and 8192 bytes. The verifier requires an explicit endpoint and separate key for custom headers. Match each OTLP header file to an enabled endpoint. SSO environment variables require separate protection. The chart leaves ZITADEL-specific bindings and managed identity Decisions outside this mapping. See [identity and trust]({{ '/Cloud-Deployment-References/#identity-and-trust' | relative_url }}).

## Sources And Precedence

```mermaid
flowchart LR
  File[Private config.yaml] --> Validate[Validate at startup]
  Validate -->|invalid| Stop[Stop with a configuration error]
  Validate -->|valid| Server[Dense-Mem server]
  Control[Control portal] --> DB[PostgreSQL runtime settings]
  DB --> Server
```

### YAML Startup Configuration

Use the [Quick Start configuration]({{ '/Quick-Start/#2-configure-and-start' | relative_url }}) and [Compose file](https://github.com/markhuangai/dense-mem/blob/main/examples/docker-compose.config-v2.yml) with an image built from that source. Verify release support before using another image. Compose mounts the private copy read-only at `/etc/dense-mem/config.yaml` and points `DENSE_MEM_CONFIG_FILE` there.

```yaml
version: 2
ai:
  verifier:
    max_concurrency: 3
```

This excerpt limits the verifier to three concurrent calls. Include `version: 2` once per document. Merge the examples below into the corresponding sections of your file. Omitted fields retain any value supplied by the deployment before defaults apply. Explicit zero and `false` count as supplied values. Empty strings follow the field's default, inheritance or required-value rules.

Use one regular file up to 64 KiB, including any comments. Relative paths resolve from the process working directory. Use exact nested keys and an integer version of 2. Quote strings resembling numbers, dates or booleans. Use decimal integers for counts and the PostgreSQL port, a finite decimal for the confidence threshold, and `true` or `false` for switches. Unknown or duplicate keys, dotted key names, lists, nulls, anchors, aliases, merge keys and explicit tags fail validation. There is no variable substitution or hot reload.

#### YAML field reference

Dots in the reference indicate nesting. For example, `ai.verifier.max_concurrency` is the `max_concurrency` field under `ai` → `verifier`. Use the section tables below for requirements and defaults.

| Group | Supported fields |
| --- | --- |
| `logging` | `level` |
| `app` | `timezone`, `user_portal_base_path` |
| `control` | `http_addr`, `portal_token` |
| `postgres` | `dsn`, `dsn_file`, `host`, `port`, `user`, `password`, `db`, `sslmode`, `max_open_conns`, `max_idle_conns`, `advisory_lock_concurrency`, `conn_max_lifetime_seconds`, `migration_timeout_seconds`, `slow_query_threshold_ms` |
| `redis` | `addr`, `password`, `db`, `tls_enabled` |
| `coordination` | `distributed_required` |
| `http` | `max_body_bytes`, `auth_verify_max_concurrency`, `rate_limit_per_minute` |
| `sse` | `heartbeat_seconds`, `max_duration_seconds`, `max_concurrent_streams` |
| `ai.embedding` | `api_url`, `api_key`, `api_key_file`, `model`, `dimensions`, `omit_dimensions`, `timeout_seconds`, `max_concurrency`, `max_batch_items` |
| `ai.verifier` | `api_url`, `api_key`, `api_key_file`, `headers_file`, `model`, `disable_temperature`, `timeout_seconds`, `max_concurrency`, `max_input_tokens`, `max_output_tokens`, `max_candidate_context_tokens`, `tokenizer` |
| `ai.remember` | `model` |
| `ai.decision` | `provider`, `auth_mode`, `api_url`, `api_key`, `api_key_file`, `model`, `max_input_tokens`, `max_question_input_tokens`, `timeout_seconds`, `max_concurrency`, `long_context_enabled` |
| `session` | `ingest_enabled` |
| `recall` | `expansion_enabled`, `disable_query_embedding` |
| `memory` | `auto_write_confidence_threshold` |
| `telemetry` | `enabled`, `scrape_token` |
| `otlp` | `enabled`, `trace_endpoint`, `metric_endpoint`, `trace_headers_file`, `metric_headers_file` |
| `exports` | `audit_enabled`, `diagnostic_bundle_enabled` |

For compatibility, YAML `memory.auto_write_confidence_threshold` and `MEMORY_AUTO_WRITE_CONFIDENCE_THRESHOLD` still accept finite numbers from 0 to 1 inclusive. YAML takes precedence, explicit zero is preserved and the application default remains `0.7`. Neither this value nor the team setting `memory_write.auto_write_confidence_threshold` affects which memories are written.

The updated Compose examples forward explicit values and the Helm chart accepts `settings.memory.auto_write_confidence_threshold` without supplying a default. Older templates may still supply `0.7`. Check the template revision you deploy.

Keep image pins, published ports, proxy configuration, database provisioning and PostgreSQL tuning in the deployment manifest. PostgreSQL owns runtime policy including the public URL, general timezone and Decision overrides.

#### Private credentials

Literal API keys, passwords and the control portal token are supported in private YAML. Restrict writes to trusted operators and grant the non-root service user read access. Keep secrets outside version control and the Docker build context. Never print a private file or rendered manifest. Each resolved credential, including the encoded DSN, must fit within 8192 bytes. Header settings still reference files.

1. Back up the working configuration privately. Verify the writable database target, embedding identity and dimensions before editing. Check each provider endpoint with its credential.
2. Reapply file permissions after replacement. Validate and recreate the server with the complete Compose file list below. For a scrape token change or rollback, update the Prometheus secret too, recreate both services and check that Prometheus can scrape the server.
3. Check `/ready` and the effective models. At INFO, `config.resolved` reports the database mode and verifier concurrency. For failures, read `config.rejected` on stderr for a field or location and repair. These records precede the database log sink.
4. To undo a configuration edit, restore the previous file on the same compatible image and repeat the restart and readiness checks. Leave the database volume in place.

Keep all active overrides in the same order for every command. This Bash example includes a mounted key. Remove the `-f provider-secret.yaml` pair if unused. Include any proxy, database, telemetry and exporter files in deployment order. Restore the matching list after a rollback or in a new shell. Omitting a file can remove a credential mount.

```bash
compose_files=(-f compose.yaml -f provider-secret.yaml)
docker compose "${compose_files[@]}" config --quiet
docker compose "${compose_files[@]}" up -d --no-deps --force-recreate --wait server
```

### Model Provider Outbound Proxy

Ordinary direct deployments need no change. When model-provider requests must use an outbound proxy, add this explicit `docker-compose.proxy.yml` beside your release-matched `compose.yaml`:

```yaml
services:
  server:
    environment:
      HTTPS_PROXY: http://egress-proxy.example.com:3128
      NO_PROXY: localhost,127.0.0.1,::1,postgres,redis
```

Replace the proxy hostname with an approved, container-reachable proxy. This Compose override configures outbound networking for the container. Docker-level proxy defaults may also apply.

Keep `ai.embedding.api_url`, `ai.verifier.api_url`, and, when enabled, `ai.decision.api_url` pointed at their **provider endpoints**, not at the proxy. Go selects `HTTPS_PROXY` for an `https://` destination and `HTTP_PROXY` for an `http://` destination; the example's `http://` proxy URL can tunnel HTTPS using CONNECT. Add `HTTP_PROXY` under the same `environment` mapping if HTTP provider URLs must also use the proxy.

`NO_PROXY` lists direct destinations. Preserve deployment-specific exceptions and add a directly reachable provider hostname such as `models.example.com` only when that provider must bypass the proxy. Go also bypasses `localhost` and loopback IP destinations automatically. These defaults are process-wide for Go HTTP clients using the default transport; they do not provide per-model proxy isolation or configure other runtimes.

Recreate the affected application service after changing its proxy configuration, using the same deployment inputs and override files as usual:

```bash
# Include any other active overrides in deployment order.
compose_files=(-f compose.yaml -f docker-compose.proxy.yml)
docker compose "${compose_files[@]}" up -d --force-recreate server
```

```mermaid
flowchart LR
  Server["Dense-Mem application"] --> Route{"Destination matches NO_PROXY?"}
  Route -->|No, HTTPS| Proxy["Outbound proxy: CONNECT provider:443"]
  Proxy --> Provider["Provider endpoint with TLS"]
  Route -->|Yes| Direct["Direct provider endpoint"]
```

Verify two explicit provider destinations with your network operator, without recording request payloads or credentials:

| Route | Required observation |
| --- | --- |
| Proxied HTTPS provider | A completed model operation **and** the intended `provider-host:port` CONNECT target in the approved proxy's connection records. Operation success alone does not prove the route. |
| Provider intentionally excluded by `NO_PROXY` | A completed operation at the intended origin and no matching connection at the proxy during that operation. |

A proxy refusal must remain a provider failure; it must not be treated as a successful direct route. Keep normal TLS verification enabled. Proxy routing does not replace certificate trust; install your approved CA in the container's trust store when the proxy inspects TLS.

See the default HTTP clients for [embedding](https://github.com/markhuangai/dense-mem/blob/main/internal/embedding/openai_provider.go), [structured assessment](https://github.com/markhuangai/dense-mem/blob/main/internal/provider/structured/openai.go), and [enabled decisions](https://github.com/markhuangai/dense-mem/blob/main/internal/provider/decision/provider.go); and Go's [ProxyFromEnvironment behavior at Go 1.27.4](https://github.com/golang/go/blob/go1.27.4/src/net/http/transport.go). Check the Go version in the Dockerfile for your build. Check your deployed image and matching examples; source behavior does not establish availability in an older release.

## Required Startup Settings

| Setting | Requirement |
| --- | --- |
| `postgres.dsn`, `postgres.dsn_file`, or PostgreSQL components | Writable single-primary database. |
| `ai.embedding.api_url`, `ai.embedding.api_key` or `ai.embedding.api_key_file` | Embedding endpoint and direct or mounted-file credential. |
| `ai.embedding.model`, `ai.embedding.dimensions` | Explicit model and positive compatible dimensions. |
| `ai.verifier.model` | Explicit assessment model. |
| `control.portal_token` | Control access in the bundled setup. |

Missing required startup settings still stop the server. With valid startup inputs, `/ready` reports structural readiness; it does not require a team, an active key, a compatible model, an OAuth grant, or a connected client.

### Check Provider Compatibility

In builds with guided setup, open **All teams** in the private Control portal. If the checklist is hidden, select [**Show guided setup**]({{ '/Portals-And-API-Keys/#guided-setup-by-role' | relative_url }}). Under **Guided setup**, open **Check provider compatibility** and select **Test providers**.

Opening or refreshing either checklist makes no model request. **Test providers** calls the authenticated `POST /control/api/onboarding/provider-test` with the empty JSON object `{}`. Control browser sessions retain their normal CSRF protection. The test does not accept user input or a proposed provider address. Each test, including a retest, can use provider quota.

The test sends a fixed synthetic item through the effective structured chat and security review, semantic assessment, then the active embedding contract. It checks the complete structured response and actual vector, not simply HTTP success. It writes no memory. The first failed stage stops the run: later stages are *untested*, not failed. A completed result identifies that run and time; it is not a persistent ready flag and does not verify optional typed Decisions or a client.

| If the run reports… | What to check before choosing **Retest providers** |
| --- | --- |
| The structured response is incomplete, or remains invalid after bounded repair | Use an endpoint/model that returns the required complete structured choice. A refusal or truncated reply is not a successful assessment. |
| Authentication, rate limit, timeout, or unavailable provider | Check the private credential source, provider permissions, capacity, and deadline for the named stage. Do not share the key or response body. |
| Embedding response or configuration mismatch | Compare the configured model and dimensions with the active search contract and the provider response. Do not change an existing database’s embedding contract merely to obtain a green check. |

Repair settings at their owner: recreate the server after changing deployment environment or the read-only startup YAML; use audited Control settings for runtime policy such as public ingress and identity. Do not edit the database directly. For an individual failure, use **Private diagnostics** and the run ID. With DEBUG enabled for a short private reproduction, correlate the probe stage, attempt, and exchange in the **server console**; detailed protected body chunks are not in the database summaries. Restrict access and remove only run-owned captures afterward. Grafana shows trends, not the individual structured validation failure. See [Telemetry and logging](#telemetry-and-logging).

### Mounted Provider Credentials

Use one credential per active role. When switching to a mounted key, explicitly clear the direct key in `config.yaml` as shown below. Omitting it can leave an inherited key active. Startup rejects two active credential sources.

```yaml
ai:
  embedding:
    api_key: ""
    api_key_file: /run/secrets/model_api_key
```

Save this override alongside `compose.yaml` as `provider-secret.yaml`.

```yaml
services:
  server:
    secrets:
      - model_api_key
secrets:
  model_api_key:
    file: ./private/model-api-key
```

Store one nonempty credential of at most 8192 bytes with an optional final LF or CRLF. Surrounding whitespace, embedded line breaks and NUL are rejected. Grant the non-root service user read access. Use separate files for an explicit verifier endpoint and enabled Decisions. A disabled Decision provider ignores its file.

```bash
# Include any other active overrides in deployment order.
compose_files=(-f compose.yaml -f provider-secret.yaml)
docker compose "${compose_files[@]}" config --quiet
docker compose "${compose_files[@]}" up -d --force-recreate --no-deps --wait server
```

Repeat after rotating a credential. Recreating the container refreshes a single-file mount after atomic replacement. Conflicting credentials, unavailable files and malformed contents stop startup.

## Listeners

Keep the main listener at port 8080 for the image health check. Set the control listener in `config.yaml` and publish ports through Compose. Keep control access private.

| Setting | Default | Meaning |
| --- | --- | --- |
| `control.http_addr` | `:8090` | Separate control listener. |
| `DENSE_MEM_PORT` | `8080` in Compose | Published main port. |
| `CONTROL_PORTAL_PORT` | `8090` in Compose | Published control port. |

## PostgreSQL And pgvector

| Setting | Application default | Meaning |
| --- | --- | --- |
| `postgres.dsn` | Empty | Full DSN; mutually exclusive with `postgres.dsn_file`. |
| `postgres.dsn_file` | Empty | Read the full DSN from this application-visible file at startup. |
| `postgres.host`, `postgres.user`, `postgres.password`, `postgres.db` | Required for component configuration | Connection components. |
| `postgres.port` | `5432` | Database connection port. Use the port reachable from the server container. |
| `postgres.sslmode` | `disable` | Driver TLS mode; configure for deployment. |
| `postgres.max_open_conns` | `25` | Per-process pool bound. |
| `postgres.max_idle_conns` | `10` | Idle pool target. |
| `postgres.conn_max_lifetime_seconds` | `1800` | Connection lifetime. |
| `postgres.migration_timeout_seconds` | `0` | No overall migration deadline; positive values are limited to 86400 seconds. Shutdown still cancels. |
| `postgres.slow_query_threshold_ms` | `200` | Positive slow-query threshold. Each slower statement logs a console WARN `slow postgres query` with its `sql_fingerprint`; the operation log persists one `slow_postgres_query_summary` per fingerprint per 60-second window ([Telemetry]({{ '/Telemetry/#postgresql-load-diagnostics' | relative_url }})). |

Configure `postgres.dsn` or the connection components with the provider's direct writable-primary endpoint, or a session-pooling endpoint that retains the same PostgreSQL backend for the full client connection. Transaction and statement pooling cannot supply these session semantics. PgBouncer's [pool-mode definition](https://github.com/pgbouncer/pgbouncer/blob/b7b67a18a6efdff8c9be81ec25cfce8c4d1ace48/doc/config.md#pool_mode) explains when each mode releases the backend; this requirement is not certification of every session-pooling deployment.

Dense-Mem's [Remember attempt fence](https://github.com/markhuangai/dense-mem/blob/main/internal/knowledge/postgres/remember_attempt_lock.go) holds a session advisory lock on a dedicated `sql.Conn` across transactions; [migrations](https://github.com/markhuangai/dense-mem/blob/main/internal/storage/postgres/migrator.go) and [search bootstrap](https://github.com/markhuangai/dense-mem/blob/main/internal/search/postgres/bootstrap.go) also use session locks. A separate direct migration connection alone does not make a transaction-pooled runtime safe, and successful startup does not prove backend affinity. External transaction multiplexing differs from Go's connection pool: the PostgreSQL pool settings above do not restore backend affinity through an intermediary. These requirements describe application source `ecb645f65f46`; verify the deployed revision.

The quickstart keeps PostgreSQL on its private network. Hosted evaluation uses a temporary loopback port selected by Docker.

Use this example for a direct connection to an external writable PostgreSQL primary requiring TLS.

```yaml
postgres:
  dsn: "postgres://example_user:example_password@db.example.com:5432/densemem?sslmode=verify-full&sslrootcert=/etc/dense-mem/certs/provider-ca.pem"
```

Replace the example connection details. Percent-encode reserved password characters when assembling the URI. For example, `p@ss/word` becomes `p%40ss%2Fword`. Use the provider hostname matching its certificate. `verify-full` requires TLS and verifies the hostname and certificate chain against the provider CA bundle. See [pgx v5.13.0 TLS documentation](https://github.com/jackc/pgx/blob/v5.13.0/pgconn/doc.go#L15-L31).

A full `postgres.dsn` takes precedence. `postgres.sslmode` applies when Dense-Mem builds the URI from component fields. See [configuration loading](https://github.com/markhuangai/dense-mem/blob/main/internal/config/config.go#L838-L894).

Mount the CA bundle at the readable `sslrootcert` path. The quickstart provisions a private database separately. Selecting an external DSN leaves that container unchanged.

### Compose Server Tuning

The example Compose files pass these PostgreSQL server settings to the `postgres` service. The defaults suit a small host; the proposed production values below suit a dedicated host with about 8 GB of RAM. A changed value applies only after the `postgres` container is recreated.

| Setting | Server setting | Compose default | Production starting value |
| --- | --- | --- | --- |
| `POSTGRES_SHARED_BUFFERS` | `shared_buffers` | `256MB` | `2GB` |
| `POSTGRES_EFFECTIVE_CACHE_SIZE` | `effective_cache_size` | `1GB` | `6GB` |
| `POSTGRES_WORK_MEM` | `work_mem` | `8MB` | `16MB` |
| `POSTGRES_MAINTENANCE_WORK_MEM` | `maintenance_work_mem` | `128MB` | `512MB` |
| `POSTGRES_SHARED_PRELOAD_LIBRARIES` | `shared_preload_libraries` | `pg_stat_statements` | `pg_stat_statements` |
| `POSTGRES_SHM_SIZE` | Container `/dev/shm` size | `256mb` | `1gb` |

Preloading `pg_stat_statements` does not create the extension; the [Operations Runbook]({{ '/Operations-Runbook/#postgresql-statement-statistics' | relative_url }}) covers that step. PostgreSQL tuning was introduced in release v2.9.2; see [implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }}).

Startup requires a writable primary and rejects unsupported replica/distributed topology, including a separate read DSN. Migration phase/count updates and liveness heartbeats follow the [migration observation contract]({{ '/Telemetry/#migration-observations' | relative_url }}). The image healthcheck has a 30-minute start period; extend startup/rollout grace for longer migrations. Budget connections across all replicas.

`postgres.dsn_file` loads once at startup. Choose at most one nonempty setting from `postgres.dsn` and `postgres.dsn_file`. Setting both fails configuration. When neither is set, Dense-Mem builds the DSN from components as before.

The file must contain one nonempty pgx connection-string line, at most 8,192 bytes plus an optional trailing LF or CRLF. Dense-Mem removes that one line terminator and preserves other bytes, including significant spaces in keyword values. NUL and embedded line breaks are invalid. An unreadable, empty, oversized, or invalid selected file stops startup without falling back to components. File errors identify the connection file setting and give a bounded reason.

For a mounted DSN, set the server-visible path in `config.yaml`.

```yaml
postgres:
  dsn_file: /run/secrets/postgres_dsn
```

Grant the server read access using this Compose override. Supply a private file for the external writable primary and mount any required CA certificates.

```yaml
services:
  server:
    secrets:
      - postgres_dsn
secrets:
  postgres_dsn:
    file: ./secrets/postgres-dsn
```

## Embedding Provider And Contract

| Setting | Application default | Meaning |
| --- | --- | --- |
| `ai.embedding.api_url` | Required | OpenAI-compatible embedding endpoint. |
| `ai.embedding.api_key` or `ai.embedding.api_key_file` | Required | Direct credential or [mounted credential file](#mounted-provider-credentials). |
| `ai.embedding.model`, `ai.embedding.dimensions` | Required | Model and response dimensions. |
| `ai.embedding.omit_dimensions` | `false` | When `true`, omit the optional `dimensions` request field; configured response dimensions remain required. Unset or `false` sends the configured positive integer. |
| `ai.embedding.timeout_seconds` | `30` | Provider ceiling within operation deadline. |
| `ai.embedding.max_concurrency` | `8` | Process-wide provider concurrency. |
| `ai.embedding.max_batch_items` | `256` | Texts per upstream HTTP request. |

**Azure OpenAI v1 embeddings (fresh installation).** Provision a `text-embedding-3-small` deployment in Azure first. Edit the embedding section of `config.yaml`. Supply the resource, deployment name and static resource API key privately.

```yaml
ai:
  embedding:
    api_url: https://YOUR-RESOURCE.openai.azure.com/openai/v1
    api_key: ""  # Fill in privately
    model: YOUR_EMBEDDING_DEPLOYMENT_NAME
    dimensions: 1536
```

The deployment name may differ from `text-embedding-3-small`. Dense-Mem appends `/embeddings` and sends `Authorization: Bearer`, the deployment name as `model`, an `input` array, and `dimensions`. Use the v1 base above, without `/embeddings`, `/deployments/...`, or a dated `api-version` query. Microsoft's [v1 API lifecycle](https://learn.microsoft.com/en-us/azure/foundry/openai/api-version-lifecycle) and [embeddings REST reference](https://learn.microsoft.com/en-us/rest/api/microsoft-foundry/azureopenai/embeddings) document this API-key path; explicit dimensions require `text-embedding-3` or later models. This example does not provide Entra token refresh.

Keep assessment on a separately configured supported provider: explicitly set both `ai.verifier.api_url` and `ai.verifier.api_key`, plus its `ai.verifier.model`, rather than inheriting the Azure embedding URL/key. Retain any `ai.remember.model` for that assessment provider and independent Decision settings; see [Assessor](#assessor) and [Typed Decision Providers](#typed-decision-providers). This recipe covers embeddings only: Azure's [structured-output restrictions](https://learn.microsoft.com/en-us/azure/foundry/openai/how-to/structured-outputs) exclude bounds such as `maxItems` used by current assessment schemas.

For an endpoint failure, check the effective base has exactly one `/openai/v1` and no copied operation/deployment suffix. For a missing-model error, check the Azure deployment alias; for authentication denial, check the resource/key pairing privately. For a dimension mismatch, check the deployed model and returned width against `1536`; follow the existing embedding-contract warning below for an existing corpus. Do not print keys while diagnosing.

This describes the [embedding transport](https://github.com/markhuangai/dense-mem/blob/main/internal/embedding/openai_provider.go) and [provider configuration](https://github.com/markhuangai/dense-mem/blob/main/internal/config/config.go); it does not establish deployed availability or live Azure validation.

An application batch preserves ordered results across upstream chunks. A failed chunk fails the whole batch; transient retries share the existing bounded retry allowance. Use 100 items where required by providers such as Workers AI BGE-M3.

Changing the configured model or dimensions is not an online vector migration. Startup checks the persisted contract. See [ANN, HNSW, And Halfvec]({{ '/ANN-HNSW-And-Halfvec/#contract-and-index-decision-guide' | relative_url }}).

For a fixed-width endpoint that rejects the optional `dimensions` field, set `ai.embedding.omit_dimensions` to `true` only after checking the provider model's documented native width. Keep `ai.embedding.dimensions` equal to that width. This illustrative example assumes an endpoint serving `nomic-embed-text` at 768 dimensions. Replace the URL, key, model, and width with your provider's values and documented native width:

```yaml
ai:
  embedding:
    api_url: https://embeddings.example.com/v1
    api_key: ""  # Fill in privately
    model: nomic-embed-text
    dimensions: 768
    omit_dimensions: true
```

Recreate the server after editing `config.yaml`. An invalid boolean stops startup. Omission does not request a different vector size or truncate responses: a returned width mismatch fails the embedding operation with an `expected ... dimensions, got ...` diagnostic. Check the configured model and native width through the existing [operator diagnostics]({{ '/Telemetry/' | relative_url }}); equal widths alone do not make models compatible.

Check your deployment revision for this option before using it. See [configuration loading](https://github.com/markhuangai/dense-mem/blob/main/internal/config/config.go#L518-L531), [request serialization](https://github.com/markhuangai/dense-mem/blob/main/internal/embedding/openai_provider.go#L183-L195), [response validation](https://github.com/markhuangai/dense-mem/blob/main/internal/embedding/openai_provider.go#L299-L306).

For an HTTPS model endpoint signed by an operator-trusted CA, add this override to the bundled server service. Verify the public CA certificate with its issuer, save that one certificate as PEM in `./certs/model-provider-ca.pem`, and make it readable by the container's `densemem` user. A CA private key is never needed.

```yaml
services:
  server:
    volumes:
      - type: bind
        source: ./certs/model-provider-ca.pem
        target: /etc/ssl/certs/dense-mem-model-provider-ca.pem
        read_only: true
        bind:
          create_host_path: false
```

Keep the existing provider URL and credential settings. Use an `https://` endpoint whose server certificate matches its hostname. This single-file mount preserves the image's default public roots. The Alpine production image includes CA certificates, and the provider HTTP transport uses Go's default transport. See the [runtime image](https://github.com/markhuangai/dense-mem/blob/main/Dockerfile#L47-L83) and [HTTP transport](https://github.com/markhuangai/dense-mem/blob/main/internal/observability/diagnostic_http.go#L36-L48).

Trust applies to Go clients using that server process's roots and is not limited to one provider or hostname. Recreate the server container after changing the certificate or mount. For an unknown issuer, check the CA file, PEM content, and readability. For a hostname mismatch, check the endpoint hostname and server certificate. Go loads additional certificate files from `/etc/ssl/certs` alongside the system bundle. See [Go's Linux root paths](https://github.com/golang/go/blob/go1.27.4/src/crypto/x509/root_linux.go) and [root loading](https://github.com/golang/go/blob/go1.27.4/src/crypto/x509/root.go#L137).

## Local Ollama For A First Memory

Use this with the fresh [YAML quickstart]({{ '/Quick-Start/#1-pin-deployment-inputs' | relative_url }}), Docker Compose, and [Ollama installed on the Docker host](https://docs.ollama.com/quickstart). Allow enough host memory for both an embedding model and a chat model. The chat endpoint must support OpenAI-compatible `/chat/completions` with `response_format` of type `json_schema` and strict structured output; plain text or JSON mode alone is insufficient. See Ollama's [OpenAI compatibility](https://docs.ollama.com/openai) and [structured outputs](https://docs.ollama.com/capabilities/structured-outputs).

Install the two model roles on that host. These are example selections, not a current Dense-Mem quality recommendation:

```bash
ollama pull nomic-embed-text
ollama pull llama3.2
```

Replace the corresponding entries in the quickstart's private `config.yaml` with:

```yaml
ai:
  embedding:
    api_url: http://host.docker.internal:11434/v1
    api_key: ollama
    model: nomic-embed-text
    dimensions: 768
  verifier:
    model: llama3.2
```

`ai.verifier.model` must be the exact installed chat-model tag; change it if you pulled another model. [`nomic-embed-text`](https://ollama.com/library/nomic-embed-text) uses 768 dimensions in this example. Dense-Mem requires a nonempty compatibility key; local Ollama ignores the example `ollama` value. It is not access control for the Ollama listener.

Omit the verifier URL and key to reuse the embedding endpoint and credential. Omit `ai.remember.model` to use the verifier model for Remember. Keep the database password, control token and image pin.

The URL is from inside the server container: `localhost` there means the container itself. Docker Desktop provides `host.docker.internal`. The quickstart Compose file also supplies `host-gateway` for native Linux, but that alias alone cannot reach Ollama bound only to host loopback. On native Linux, configure Ollama's `OLLAMA_HOST` to a specific private Docker bridge host address reachable from the server network, and use that address in `ai.embedding.api_url` if the alias resolves elsewhere. Restrict access to that private network with the host firewall. Keep the listener private; do not bind it to all network interfaces. See [Ollama's bind-address guidance](https://docs.ollama.com/faq#how-do-i-configure-ollama-server).

```mermaid
flowchart LR
  Server["Dense-Mem container"] --> Embedding["Ollama /v1/embeddings"]
  Server --> Chat["Ollama /v1/chat/completions"]
  Embedding --> Evidence["Remember outcome"]
  Chat --> Evidence
```

Start the stack using the quickstart, then complete [Create A Credential And Connect]({{ '/Quick-Start/#3-create-a-credential-and-connect' | relative_url }}) and [Discover And Test Memory]({{ '/Quick-Start/#4-discover-and-test-memory' | relative_url }}). Inspect the terminal Remember outcome, recall the note, and trace its Evidence ID. Health/readiness or an Ollama model listing alone does not prove a successful memory write. Historical local-model results under the retired graph contract do not establish quality for this Evidence workflow.

| Symptom | Bounded check and correction |
| --- | --- |
| Embedding response reports `expected 768 dimensions, got ...` | Check the installed embedding tag and its actual output width against `ai.embedding.dimensions`. Correct the pair for a fresh database; an existing database's persisted contract requires the [embedding-contract procedure]({{ '/ANN-HNSW-And-Halfvec/#contract-and-index-decision-guide' | relative_url }}), not a dimension-only edit. |
| Provider connection refused or timeout | Check the container-visible URL includes `/v1`, host alias resolution, Ollama's listening address, and private firewall reachability. A successful request from the host's loopback does not establish container access. Use the existing [operator diagnostics]({{ '/Telemetry/' | relative_url }}) to distinguish transport failures from model/schema rejection. |

See [configuration loading](https://github.com/markhuangai/dense-mem/blob/main/internal/config/config.go), [embedding validation](https://github.com/markhuangai/dense-mem/blob/main/internal/embedding/openai_provider.go), and [structured transport](https://github.com/markhuangai/dense-mem/blob/main/internal/provider/structured/openai.go). Use matching image/example files and check your deployed revision; source support does not establish availability in an older release. This guide does not claim runtime validation against a real Ollama installation.

## Search Index Construction

Bootstrap derives strategy from dimensions and persists compatible embedding/index/projection identities. Current construction uses HNSW `m=16`, `ef_construction=64`, query bootstrap `ef_search=40`, and a 200-candidate bound; execution can raise query search breadth for that bound. These are server-owned parameters, not a public ranking mode.

Physical limits and strategies are owned by [ANN, HNSW, And Halfvec]({{ '/ANN-HNSW-And-Halfvec/' | relative_url }}).

## Assessor

| Setting | Application default | Meaning |
| --- | --- | --- |
| `ai.verifier.api_url` | Embedding base URL when unset | An explicitly set URL requires an explicitly supplied verifier credential, even when its text equals `ai.embedding.api_url`. |
| `ai.verifier.api_key` or `ai.verifier.api_key_file` | Embedding key only when verifier URL and both verifier credential sources are unset | Direct assessment credential or [mounted file](#mounted-provider-credentials). Either source can override the key while inheriting the embedding URL. |
| `ai.verifier.headers_file` | Unset | Server-visible JSON file of additional structured-chat gateway headers, read once at startup. |
| `ai.verifier.model` | Required | Assessment model. |
| `ai.remember.model` | Verifier model | Optional Remember/session model override. |
| `ai.verifier.disable_temperature` | `false` | Omit the temperature argument. |
| `ai.verifier.timeout_seconds` | `60` | Provider timeout within remaining operation/phase budget. |
| `ai.verifier.max_concurrency` | `5` | Process-wide provider gate. |
| `ai.verifier.max_input_tokens` | `200000` | Complete assessment request/history bound. |
| `ai.verifier.max_output_tokens` | `65536` | Response acceptance bound. |
| `ai.verifier.max_candidate_context_tokens` | `50000` | Candidate-context bound. |
| `ai.verifier.tokenizer` | `o200k_base` | Accounting tokenizer. |

Set limits that the configured model supports. Bounds include schema, instructions, context, and regeneration history. Processing order and complete-response retries are defined in [Memory Write Pipeline]({{ '/Write-Pipeline/' | relative_url }}).

For a gateway that needs additional credentials, set `ai.verifier.api_url` explicitly and supply the verifier key through `ai.verifier.api_key` or `ai.verifier.api_key_file`. The client uses that key for bearer authorization. Mount a separate private JSON file for the gateway headers and set `ai.verifier.headers_file` to its path **inside the server container**. Only structured `/chat/completions` requests use these headers, including Remember/session model overrides. Embeddings and typed Decisions use separate clients.

For example, select the headers your gateway actually requires; the values below are credential placeholders:

```yaml
ai:
  verifier:
    api_url: https://gateway.example/v1
    api_key: ""  # Fill in privately
    headers_file: /run/secrets/verifier_headers
```

```json
{"Helicone-Auth":"Bearer REPLACE_WITH_GATEWAY_KEY","Ocp-Apim-Subscription-Key":"REPLACE_WITH_SUBSCRIPTION_KEY"}
```

The file accepts a JSON object of at most 16 string-valued HTTP headers within 8192 bytes. Names are limited to 128 bytes; values to 2048 printable ASCII bytes without surrounding whitespace. Case-insensitive duplicate names, invalid JSON or header syntax, unavailable files, and reserved headers fail startup. Reserved headers include transport headers (`Host`, `Content-Type`, `Content-Length`, `Connection`), `Authorization`, cookies, proxy and forwarding headers, `User-Agent`, and route/method overrides. Operators remain responsible for the meaning of custom header names at their gateway.

When the file supplies any headers, the structured client refuses all redirects. Configure the final trusted endpoint directly. File edits require a new server startup. Keep the file outside the repository, restrict its permissions while allowing the container's server user to read it, and use the [read-only Compose secret mount procedure](https://github.com/markhuangai/dense-mem/blob/main/examples/README.md#structured-gateway-credentials). Use an application image and matching example files that include this support.

## Prompt caching

In **Administration → Service settings → Prompt caching**, check which routes support the switch. Choose the value, select **Review changes**, save and refresh. This setting covers every team. Each new operation reads the saved preference once, including on another replica. In-flight batches, repairs and retries keep the original value. A missing value defaults to off. An invalid value can be repaired by saving either choice. An unavailable read requests off with an unverified warning.

Off requests explicit caching without breakpoints on supported direct OpenAI Decisions and Chat Completions routes. On allows provider defaults. Unverified gateways, aliases and other providers manage their own caching. Topic models can differ from the default generation model. A rejected override remains a failure. Embeddings and host conversations are independent. The private Control API uses GET and PATCH at `/control/api/config/prompt-cache` with a single item such as `{"items":[{"key":"PROMPT_CACHE_ENABLED","value":"false"}]}`. Check that the running image includes this control before relying on it.

**中文说明** 在管理端的服务设置中打开“提示缓存”，核对适用的模型，选择开关值，核对更改后保存并刷新。默认关闭，对所有团队的下一次操作生效。关闭时，支持的直连请求会使用无断点的显式模式。开启后采用提供商默认策略。网关和不支持的模型仍可能缓存。宿主应用自行管理对话。

## Typed Decision Providers

Decisions are optional. **Administration → Service settings → Model decisions** applies to every team on the server. The project-memory client cannot select a provider. For a project-only trial, use a separate instance with synthetic Evidence. Save the other five preferences off before configuring the provider and leave **Recall reranking** on. Select **Review changes**, then **Save config**.

API-key mode requires an independent credential. Supply one key privately or mount a file readable by the server. The following example assumes a mounted file.

```yaml
ai:
  decision:
    provider: openai
    api_url: https://api.openai.com/v1
    model: gpt-6-luna
    api_key: ""
    api_key_file: /run/secrets/decision_api_key
    max_input_tokens: 32000
    max_question_input_tokens: 32000
    long_context_enabled: false
```

To switch providers, replace the first three values and supply the corresponding key. The server appends the endpoint path to the base URL.

| Provider | Base URL | Model and limits |
| --- | --- | --- |
| `openai` | `https://api.openai.com/v1` | `gpt-6-luna`. Start at 32,000 tokens for both limits. A model's advertised input capacity does not establish the Decisions endpoint limit. |
| `typesafe` | `https://api.typesafe.ai/v1` | Pin `jev-1.16.0` or retain `jev-1.14.0`. [Aliases can move](https://docs.typesafe.ai/models). The body limit is 32 MiB. |
| `gemini` | `https://generativelanguage.googleapis.com/v1beta` | `gemini-decision-2` or `gemini-decision-1`. The [262,144-token ceiling](https://aistudio.google.com/docs/decisions-api#limits) covers input and all questions together. Keep long context off. |
| `microsoft` | `https://<resource>.services.ai.azure.com/providers/microsoft/v1` | Use the deployment name for [Microsoft-Decision-1.1](https://learn.microsoft.com/en-us/azure/foundry/foundry-models/how-to/use-foundry-models-microsoft-decision). Set both limits explicitly. Start at 32,000 each. Shared state plus each question must fit within 32,768 tokens. The aggregate request has its own budget. |

Review [Google's data-use terms](https://aistudio.google.com/docs/models/gemini-decision-2#pricing) before enabling a provider for private data. Free-tier content may be used to improve products. Use an approved account and check representative labeled batches before changing models. Gemini Decision 2 uses spread-aware score confidence. Confidence and probability have different meanings, and routing thresholds stay unchanged.


| Setting | Default or requirement |
| --- | --- |
| `ai.decision.provider` | Defaults to `disabled`. Choose `openai`, `typesafe`, `gemini` or `microsoft` to enable. |
| `ai.decision.auth_mode` | Omitted or empty selects `api_key`. Only direct Microsoft Foundry supports `managed_identity`. |
| `ai.decision.api_url`, `ai.decision.model` | Required when enabled. |
| `ai.decision.api_key` or `ai.decision.api_key_file` | Independent direct credential or [mounted file](#mounted-provider-credentials), required in API-key mode. The file is not opened when disabled. |
| `ai.decision.max_input_tokens` | Explicit positive per-request limit when enabled. |
| `ai.decision.max_question_input_tokens` | Positive and at most the request limit. Required for TypeSafe and Microsoft. If omitted for OpenAI or Gemini, it follows the effective request limit. |
| `ai.decision.timeout_seconds` | `10`; maximum 86400. |
| `ai.decision.max_concurrency` | `4`; maximum 128. |
| `ai.decision.long_context_enabled` | `false`; TypeSafe only. |

TypeSafe configuration is capped at 64000 request / 32000 question tokens by default, or 262000 for both with explicit long-context opt-in. These are configured request ceilings, not measurements of provider capability or latency.

**Model decisions** stores six independent preferences and optional input budget overrides.

| Capability | Key |
| --- | --- |
| Intake | `DECISION_DEDUPLICATION_ENABLED`, `DECISION_SECURITY_REVIEW_ENABLED`, `DECISION_CONFLICT_REVIEW_ENABLED` |
| Organization | `DECISION_TOPIC_ASSIGNMENT_ENABLED` controls assignment, consolidation, and Evidence equivalence; `DECISION_COMMUNITY_PLACEMENT_ENABLED` controls Community placement. |
| Recall | `DECISION_RECALL_RERANKING_ENABLED` |

Missing preferences default true after successful settings load. Effective enablement requires a configured Decision provider. Explicit false persists. On refresh failure the last valid snapshot is marked stale. Required work fails when no valid snapshot is available.

Set `DECISION_MAX_INPUT_TOKENS` for a request and `DECISION_MAX_QUESTION_INPUT_TOKENS` for its shared state plus one question. Each override must be a positive integer, and the question limit cannot exceed the request limit. Clearing an override restores the startup value or its inheritance rule. New operations use the saved settings within five seconds.

Recall sends the query, relevant filters, time or bridge context and up to 50 authorized candidates per space for scoring. Remember sends submitted content and authorized candidates for the enabled checks. Batches keep related questions together, with at most 400 questions and 64 MiB per request, subject to lower provider limits. Local token counts are estimates. Oversized groups fail without truncating Evidence.

### Microsoft Foundry Decisions

Use an image and matching Compose files containing the [adapter implementation](https://github.com/markhuangai/dense-mem/blob/main/internal/provider/decision/adapter.go). Source availability does not establish deployment. Check resource quota, data processing terms and representative labeled cases before sending private Evidence. Copilot access alone does not grant inference access.

```yaml
ai:
  decision:
    provider: microsoft
    api_url: https://<resource>.services.ai.azure.com/providers/microsoft/v1
    model: <your-deployment-name>
    auth_mode: api_key
    api_key: ""
    api_key_file: /run/secrets/foundry-key
    max_input_tokens: 32000
    max_question_input_tokens: 32000
    long_context_enabled: false
```

Mount the key file read-only using [mounted provider credentials](#mounted-provider-credentials). Send text and JSON only. The deployment alias may differ from the required returned model ID `microsoft-decision-1.1`. A mismatched model or invalid distribution fails validation.

For Azure-hosted servers enable the host’s system-assigned identity, grant [Cognitive Services User or equivalent inference access](https://learn.microsoft.com/en-us/azure/foundry/foundry-models/how-to/configure-entra-id) on the resource and allow access to the host identity service. Keep the direct HTTPS base above on port 443, set `ai.decision.auth_mode` to `managed_identity` and set both `api_key` and `api_key_file` to `""`. The SDK obtains and refreshes tokens automatically. An authentication phase failure happens before inference. For an HTTP 401 or 403 check permissions on the target resource.

### Decision gateways

In API-key mode set `ai.decision.api_url` to the approved gateway base including its path prefix. Exclude the final route, embedded credentials, queries and fragments. Use HTTPS, which Microsoft requires. Supply the gateway key through `ai.decision.api_key` or its mounted file. The gateway receives that key and all submitted data. It must support the selected Decisions protocol and handle upstream credentials. A chat-only proxy cannot serve these requests.

| Provider | Example base | Appended route | Gateway key header |
| --- | --- | --- | --- |
| `openai` | `https://gateway.example.com/openai/v1` | `/decisions` | `Authorization: Bearer` |
| `typesafe` | `https://gateway.example.com/jev/v1` | `/systemone` | `Authorization: Bearer` |
| `gemini` | `https://gateway.example.com/google/v1beta` | `/decisions` | `x-goog-api-key` |
| `microsoft` | `https://gateway.example.com/foundry/v1` | `/systemone` | `api-key` |

Redirects and alternate credential fallback are disabled. Check the logged endpoint and appended path on 404. For 401 or 403 verify the native header and gateway key. Status alone cannot identify which hop rejected the request. Microsoft 422 indicates a rejected request, so check deployment and questions. For 429 check quota and retry timing.

For a [network forward proxy](#model-provider-outbound-proxy), keep the intended API base and set `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` on the server process as appropriate. The Decision key authenticates the API endpoint only.

### Verify Decision processing

1. Restart with the updated YAML file. Recreate the server container when using Compose. In **Model decisions** or authenticated private `GET /control/api/config/decisions`, verify provider, model, limits and effective preferences. Clear incompatible saved overrides before dispatch. A stale snapshot means the last settings refresh failed.
2. Call `recall_memory` with a query that matches at least two authorized items. In the same operation, look for a successful `decision.exchange.completed` and `decision.policy.completed` with action `apply_relevance_scores`. Equal scores preserve the original order.
3. If Recall reports `decision_reranking_unavailable`, it kept the original ranking. Check the matching task and exchange reason codes. A malformed reply can trigger one complete regeneration. A required Remember failure stores no partial Evidence. On older builds an unknown `cache_write_tokens_details` field requires a decoder update. Raising token limits cannot correct that error.
4. For an isolated reproduction at DEBUG, read protected console logs for `decision.exchange.payload` by operation, task, batch, attempt and direction. Payload chunks stay out of the portal log sink. Capture above 16 MiB is explicitly unavailable. Protect these logs as Evidence. To roll back, restore the previous startup settings or set `ai.decision.provider` to `disabled`, restart and recheck saved preferences.

These instructions describe the [application source for Decision support](https://github.com/markhuangai/dense-mem/blob/main/adr/architecture.md#decision-providers). Check the revision in your deployed image before using these settings.

## Recall Search Modes

| YAML field | Default | Effect |
| --- | --- | --- |
| `recall.expansion_enabled` | `false` | Adds bounded term and current shared Topic expansion before optional reranking. |
| `recall.disable_query_embedding` | `false` | Runs the lexical Recall arm without embedding the question. Remember still requires write embeddings. |

### Evidence-led follow-up searches

On a build that includes this feature, sign in to the **private Control
Portal → Administration → Service settings → Recall**. **Multi-hop Recall**
defaults to off for all teams. Select the desired value, then **Review changes →
Save config**. Refresh to verify the saved value. Saving changes the PostgreSQL
setting used by every replica: the next Recall sees it without a restart, and
a request already in progress keeps its starting value. Turning it off
restores ordinary retrieval without changing stored Evidence.

**Upgrading from an early preview:** Remove `recall.multi_hop_enabled` from
YAML before starting this version, even if it was `false`. The configuration
loader rejects the old field. The old `RECALL_MULTI_HOP_ENABLED` environment
variable is ignored; use the portal to opt in again.

This is not a YAML or environment setting, a team preference, or the **Model
decisions → Recall reranking** switch. The end-user portal and MCP clients
cannot change it. Operators can verify it at `GET /control/api/config/recall`.
The [private control API](https://github.com/markhuangai/dense-mem/blob/main/internal/http/control_portal_recall_config.go#L37-L54)
accepts a control token or a signed-in control session. Saving sends one item
in a PATCH; session-based writes require CSRF protection. The response’s
`data.effective.multi_hop_enabled` is a Boolean. No saved row means off; an
invalid saved row is flagged and safely treated as off. Review and save either
off or on to repair it. If a read or save cannot be verified, refresh before
trying again.

**中文操作：** 在私有控制门户依次打开 **Administration → Service settings → 召回（Recall）**，
调整 **多跳召回**，核对并保存。默认对所有团队关闭；保存后各副本的下一次召回立即采用新设置，
无需重启，正在处理的请求不受影响。开启可能增加模型调用和搜索。如果提示保存值无效，
可重新保存“关闭”或“开启”来修复；如果无法确认保存结果，请先刷新。

**从早期预览版升级：** 启动本版本前，请从 YAML 中删除 `recall.multi_hop_enabled`，
即使旧值为 `false`，否则配置校验会拒绝启动。旧环境变量 `RECALL_MULTI_HOP_ENABLED`
会被忽略；需要开启时，请在控制门户中设置。

A configured [Decision provider](#typed-decision-providers) with current,
compatible settings assesses the evidence even when **Recall reranking** is off.
Only an absent or disabled Decision provider uses the configured Remember
model (`ai.remember.model`, falling back to `ai.verifier.model`). A stale or
failed enabled route does not switch providers. The selected provider receives
the admitted question and Evidence, so use an endpoint approved for that data.
See [Recall Ranking]({{ '/Recall-Ranking/#optional-evidence-led-multi-hop' | relative_url }})
for scope, limits and failure behavior.

<span id="ontology-maintenance"></span>

## Topic Maintenance

These are runtime `app_config` keys edited in the control portal:

| Key | Default or bound |
| --- | --- |
| `TOPIC_MAINTENANCE_ENABLED` | `false`. |
| `TOPIC_MAINTENANCE_CADENCE_HOURS` | `12`; accepts 12 or 24. |
| `TOPIC_MAINTENANCE_START_TIME_LOCAL` | `03:00`, strict HH:MM. |
| `TOPIC_MAINTENANCE_MODEL` | Empty; optional composed-model override. |
| `TOPIC_MAINTENANCE_MAX_CONCURRENCY` | `1`; range 1–8. |
| `TOPIC_MAINTENANCE_TEAM_MAX_CONCURRENCY` | `1`; range 1–8. |
| `TOPIC_MAINTENANCE_TEAM_OVERRIDES_JSON` | Empty list; at most 128 unique team overrides, each concurrency 1–8. |
| `TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS` | Empty until configured; 1–1000000000, and must leave room for output. |
| `APP_TIMEZONE` | General runtime timezone, set under **Settings → General**; `Local` until changed. The startup `app.timezone` field is validated but does not set this key. |

Configure the model's full request context, including response headroom. Topic-vector backfill uses the active embedding contract and batches up to 256 Topics; the configured embedding provider still controls its upstream request size. Manager Save makes no embedding or Decision call. The Topic storage upgrade migrates all eight supported `ONTOLOGY_MAINTENANCE_*` settings to the corresponding `TOPIC_MAINTENANCE_*` keys. See [Topics And Organization]({{ '/Topics-And-Organization/' | relative_url }}) and [Operations Runbook]({{ '/Operations-Runbook/#topic-maintenance' | relative_url }}).

## Redis, Rate Limits, And Streams

| Setting | Default |
| --- | --- |
| `redis.addr`, `redis.password` | Empty. |
| `redis.db` | `0`. |
| `redis.tls_enabled`, `coordination.distributed_required` | `false`. |
| `http.max_body_bytes` | `1048576`. |
| `http.auth_verify_max_concurrency` | `8`. |
| `http.rate_limit_per_minute` | `100`. |
| `sse.heartbeat_seconds`, `sse.max_duration_seconds` | `30`, `300`. |
| `sse.max_concurrent_streams` | `10`. |

During an authenticated MCP POST event stream, a quiet tool call sends an SSE comment (`:` followed by a blank line) at the positive `sse.heartbeat_seconds` interval, even without a progress token. The comment keeps the connection active without reporting a processing stage or acknowledging success. Read the single terminal result or error for the outcome.

Set each proxy's idle timeout above the heartbeat interval and disable response buffering where necessary. Verify that comments pass through your proxy path. `sse.max_duration_seconds` and proxy overall request limits still apply.

Check your deployment revision for POST keepalive support. See [startup defaults](https://github.com/markhuangai/dense-mem/blob/main/internal/config/config.go#L506-L519), [production composition](https://github.com/markhuangai/dense-mem/blob/main/cmd/internal/serverapp/transport_composition.go), [POST transport](https://github.com/markhuangai/dense-mem/blob/main/internal/mcp/sdk_server.go#L221-L255), and [stream duration enforcement](https://github.com/markhuangai/dense-mem/blob/main/internal/sse/lifecycle.go#L156-L179).

Multiple instances require shared coordination. Redis failure cannot silently switch a distributed deployment to independent process counters. Deployment procedures are in [Public HTTPS And Redis]({{ '/Public-HTTPS-And-Redis/' | relative_url }}).

## Runtime SSO, OAuth, And Private Memory

| Runtime key | Default |
| --- | --- |
| `PUBLIC_BASE_URL` | Empty runtime key; shared public base for SSO and MCP. For an opt-in portal mount, use the same path as `app.user_portal_base_path`; see [path-prefix setup]({{ '/User-Portal-SSO/#knowledge-portal-behind-a-path-prefix' | relative_url }}). |
| `SCIM_PUBLIC_BASE_URL`, `CONTROL_PUBLIC_BASE_URL` | Empty runtime keys; dedicated ingress bases. |
| `SSO_ENTITLEMENT_CACHE_TTL_SECONDS` | `300`. |
| `SSO_SESSION_TTL_SECONDS` | `28800`. |
| `SSO_STATE_TTL_SECONDS` | `600`. |
| `SSO_HTTP_TIMEOUT_SECONDS` | `10`. |
| `SSO_COOKIE_SECURE` | Derived from the public URL when unset. HTTPS enables secure cookies. An explicit value overrides that default. |
| `PRIVATE_MEMORY_RETENTION_DAYS` | `0` disables scheduled retention. Allowed range is 0–36500. |

SCIM and Control retain their dedicated HTTPS ingress settings. Provider secret references resolve from the server environment. [User Portal SSO]({{ '/User-Portal-SSO/' | relative_url }})

## MCP OAuth Authority

Built-in MCP OAuth first shipped in v2.9.2. The shared setting below applies to images containing the public URL migration. Check the deployed image before following the upgrade steps. [Implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }})

In Control → **Settings → SSO runtime → Public base URL**, save the externally reachable address, for example `https://memory.example.com`. This writes the PostgreSQL runtime setting `PUBLIC_BASE_URL`. Dense-Mem derives its MCP resource at `<base>/mcp`, its built-in issuer at `<base>`, and the employee OIDC callback at `<base>/ui/api/sso/callback`. MCP clients such as Gemini supply their own registered callback to receive the authorization code.

Use an absolute HTTPS URL, up to 2,048 bytes. HTTP is accepted only for loopback hosts such as `localhost`, `127.0.0.1`, or `[::1]`. Optional ports must be in the range 1–65535. Paths may contain literal letters, digits, `.`, `_`, `~`, and `-` in ordinary segments. A terminal slash is removed. Credentials, query and fragment delimiters, percent-escaped paths, empty interior segments and dot segments are rejected. Include any deployment prefix in the base. For an issuer at `https://memory.example.com/lab`, the public client resource is `https://memory.example.com/lab/mcp`.

| Configuration | Authority | Discovery and built-in endpoints |
| --- | --- | --- |
| Runtime settings are unreadable or the base is invalid | `unavailable` | HTTP 503. Restore access or correct the base. |
| Empty public base | `dormant` | Discovery returns 404. Direct API keys work at `/mcp`. |
| Valid public base | `builtin` | Dense-Mem serves discovery, consent and token endpoints. |

On [images with the single issuer change]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }}), an unreadable login provider list leaves discovery and independent team-key consent available. Consent shows that employee sign-in is unavailable. A failed sign-in or required entitlement check denies the affected request. Remove `protected_resource` from provider create and update requests. Sending it returns 422 without changing the provider.

Control reports the resolved mode, reason, public base and active grant count. To use employee SSO during built-in consent, configure an enabled login provider and register the employee callback with that provider. An issuer using a path prefix must publish both its prefixed endpoints and the advertised RFC well-known paths at the origin. With `app.user_portal_base_path` unconfigured (empty or `/`), the portal loads assets at the origin’s `/ui/`; ingress must serve or rewrite those assets. To mount the portal under the same prefix, set `app.user_portal_base_path` and recreate the server; see [path-prefix setup and discovery routing]({{ '/User-Portal-SSO/#knowledge-portal-behind-a-path-prefix' | relative_url }}). [Provider setup]({{ '/User-Portal-SSO/#provider-fields' | relative_url }}) · [OAuth operations]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }})

### Base Path Upgrade Check

Before upgrading an installation with separate `SSO_PUBLIC_BASE_URL` and `MCP_PUBLIC_BASE_URL` settings, verify a restore-tested database backup and read both complete values on the old version. Use Control → **Settings → SSO runtime** or its authenticated settings API. Check the scheme, host, explicit port and complete path against the rules above. Two paths on one host can identify different issuers.

| Saved values on the old version | Result of the migration |
| --- | --- |
| Both empty | Saves an empty shared setting. Direct keys continue to work. |
| Only MCP is valid | Preserves that issuer and its root and named grants. Employee sign-in uses the callback under that base. |
| Only SSO is valid | Uses the SSO base and activates built-in MCP OAuth automatically. Users approve fresh connections. |
| Both valid and equal after trailing-slash normalization | Preserves the complete address. |
| Two different nonempty values or either populated value is invalid | Stops before changing the settings or grants. Repair the old settings and retry. |

1. Drain public sign-in, OAuth and MCP traffic. If both saved addresses differ, **keep the original valid MCP issuer through migration**. On the running old version, change only the SSO base to that address. If the old MCP value cannot be repaired, clear it and set SSO to the intended valid address. The destination will require fresh consent.
2. Stop all old instances and settings writers, then start the upgrade. Migration failure before the listener starts reports `public_base_url_conflict` or `public_base_url_invalid` in the server log. Follow the named repair on the old version. After a successful migration, writes must use `PUBLIC_BASE_URL`.
3. Confirm the new public base and authority mode in Control. Register the displayed employee callback with the identity provider if it changed. Verify browser approval and an authenticated MCP read before restoring public traffic.
4. Keep existing `/mcp` or named connections that use the original valid issuer. Replace each old `<old-base>/teams/<team-id>/mcp` client URL with `<base>/mcp`. Direct API-key clients can reuse their current key. Built-in OAuth clients must approve a fresh connection. The retired route and its metadata return 404. Migration expires pending team-scoped requests and identified codes and revokes their grant families. The original audience remains in retained history.

If moving the issuer after migration, choose a destination with no live authorization material for its root or named resources. For example, moving from `https://memory.example.com` to `https://memory.example.com/teams/T` would make a former scoped audience look like the new root. Keep issuance closed, drain instances and in-flight requests, revoke all live families at a colliding audience, and wait for its pending requests and codes to expire before changing **Public base URL**. If historical authorization is ambiguous, require fresh approval at that audience. The update refuses a destination with live material. An **unchanged** issuer already mounted at `/teams/T` keeps its legitimate root and named grants.

If the old settings page fails to load, a running old server still accepts an authenticated `PATCH /control/api/config/sso`. Both legacy keys can be repaired in one request. For example, to align SSO to an existing valid MCP issuer, submit `{"items":[{"key":"SSO_PUBLIC_BASE_URL","value":"https://memory.example.com"}]}`, substituting the full original MCP base. If the old service itself cannot start, restore a matching pre-upgrade backup and binary in isolation and correct the saved values before retrying. An older binary cannot run against a newer Goose history.

The migration is forward-only. Before admitting new writes, a rollback requires the verified pre-upgrade backup and matching old binary. After new writes, recover forward to preserve them. [Migration operations]({{ '/Operations-Runbook/' | relative_url }})

## Private Session Ingestion

`session.ingest_enabled` is a startup boolean, default `false`. Restart after changes. Intake reuses configured extraction/assessment, tokenizer, provider-concurrency, and embedding owners. Missing required capabilities make the tool unavailable. Disablement stops new intake while preserving compatible durable history.

## Recall Feedback

The collection and retention settings were removed with [Recall feedback]({{ '/Recall-Feedback/' | relative_url }}). The audit retention setting does not control disposal of existing feedback.

## Telemetry And Logging

| YAML field | Default |
| --- | --- |
| `logging.level` | `trace`; accepts trace/debug/info/warn/warning/error/fatal. |
| `telemetry.enabled` | `false`. |
| `telemetry.scrape_token` | Required when telemetry is enabled. |

**Before upgrading** to a build containing [#1190](https://github.com/markhuangai/dense-mem/issues/1190), remove `prometheus_url`, `prometheus_job` and `query_timeout_seconds` from `telemetry` in server YAML and `settings.telemetry` in Helm values. Both reject these keys even when empty or telemetry is disabled. Check saved release overrides before upgrading. Follow the [chart upgrade guidance](https://github.com/markhuangai/dense-mem/blob/main/charts/dense-mem/README.md) to avoid reusing obsolete keys and to plan for a restart when the ConfigMap checksum changes.

Those builds ignore `TELEMETRY_PROMETHEUS_URL`, `TELEMETRY_PROMETHEUS_JOB` and `TELEMETRY_QUERY_TIMEOUT_SECONDS`. Remove them from deployment environments. Keep the scrape token and any OTLP configuration. Confirm the version of your deployed image separately from the chart and [move monitoring queries to Grafana or Prometheus]({{ '/Telemetry/#observation-surfaces' | relative_url }}).

`fatal` records severity without exiting. Edit these runtime settings under **Settings → Operation Logs**.

| Runtime key | Default | Range |
| --- | --- | --- |
| `OPERATION_LOG_RETENTION_DAYS` | 30 days | 1–365 |
| `OPERATION_LOG_MAX_MIB` | 1,024 MiB | 16–1,048,576 |

The storage threshold is available in builds containing the operation-log maintenance change. [Application PR #983](https://github.com/markhuangai/dense-mem/pull/983)

Rate-card keys are `TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS`, `TELEMETRY_COST_VERIFIER_OUTPUT_USD_PER_MILLION_TOKENS`, `TELEMETRY_COST_EMBEDDING_INPUT_USD_PER_MILLION_TOKENS`, and `TELEMETRY_COST_MODEL_PRICES_JSON`. Operational interpretation belongs to [Telemetry]({{ '/Telemetry/' | relative_url }}).

## Audit log retention

In builds with audit retention, open **Service settings → Audit log retention**
in Control. The installation-wide `AUDIT_LOG_RETENTION_DAYS` setting defaults
to **30 days**. Save a whole number from 1 to 365. Clearing the field and
saving restores 30 days. Zero cannot disable cleanup. Operation log settings
and their storage threshold do not affect audit events.

Cleanup starts when the server starts and runs hourly. It removes eligible
local team and system events older than the selected number of 24-hour
periods, including maintenance, erasure and deleted-team events. Events
remain visible to authorized readers until a batch commits. A large backlog
can take several batches.

After `20261231135819`, cleanup skips teams locked for deletion and
spaces undergoing erasure, then revisits them later. A queued erasure
alone does not delay expiry. Accounting, Evidence, historical audit
projections, erasure receipts and backups have separate retention rules.
For earlier builds, check the release guide for transfer-related restrictions.

**Shortening the window can permanently remove history.** Increasing it
later cannot restore deleted events. Review [upgrade precautions]({{ '/Operations-Runbook/#audit-retention-upgrade' | relative_url }})
and [export limits]({{ '/Telemetry/#enterprise-exports' | relative_url }}).
If Control shows an invalid value, cleanup pauses until an administrator
saves a valid window or explicitly resets it.

## Enterprise Exports

| YAML field | Default or requirement |
| --- | --- |
| `otlp.enabled` | `false`; requires telemetry and at least one endpoint. |
| `otlp.trace_endpoint`, `otlp.metric_endpoint` | Empty; full independent HTTP(S) destination URLs. |
| `otlp.trace_headers_file`, `otlp.metric_headers_file` | Empty; explicitly mounted JSON header files. |
| `exports.audit_enabled`, `exports.diagnostic_bundle_enabled` | `false`; gate private administrative downloads. |

Destination URLs reject credentials, queries, and fragments. Header files allow at most 16 valid headers within 8192 bytes. Values participate in operational credential protection and are not exposed in config serialization. Export bounds and content contracts belong to [Telemetry]({{ '/Telemetry/#enterprise-exports' | relative_url }}).

## Memory housekeeping

In builds with [search headings]({{ '/Vector-Search-And-Ranking/#search-headings' | relative_url }}), open **Memory housekeeping** for progress. Heading processing is built in. The enable, pause and schedule controls apply only to Topics. Review provider access and cost before upgrading because historical processing includes eligible private items.

If a provider returns `credit_balance_exhausted`, housekeeping records the item as failed and stops retrying it. Ordinary search remains available. Restoring credits alone does not resume the item. Recovery requires separate administrative action.
