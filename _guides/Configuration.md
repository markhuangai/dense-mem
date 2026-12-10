---
title: "Configuration"
permalink: "/Configuration/"
legacy_source: "Configuration.md"
workflows: ["deploy","storage"]
---

# Configuration

Startup environment variables configure connections, providers, listeners, and hard bounds. PostgreSQL-backed runtime settings configure supported operator policy. This page owns setting names and defaults; procedures belong to [Operations Runbook]({{ '/Operations-Runbook/' | relative_url }}).

## Sources And Precedence

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart LR
  Environment["Deployment environment"] --> Startup["Validated startup configuration<br/>Restart to change"]
  Database[("PostgreSQL app_config")] --> Runtime["Validated runtime snapshot"]
  Control["Private control settings"] --> Database
  Startup --> Effective["Effective operation configuration"]
  Runtime --> Effective
```

Compose forwards a selected set of environment variables. Use a deployment override for additional startup variables. Runtime keys are not automatically environment overrides. Examples can explicitly choose values different from application defaults.

### Model Provider Outbound Proxy

Ordinary direct deployments need no change. When model-provider requests must use an outbound proxy, add this explicit `docker-compose.proxy.yml` beside your release-matched `docker-compose.yml`:

```yaml
services:
  server:
    environment:
      HTTPS_PROXY: http://egress-proxy.example.com:3128
      NO_PROXY: localhost,127.0.0.1,::1,postgres,redis
```

This uses `server` for base and expert Compose. For the demo manifest, replace `server` with `demo` in both the override and the command below. Replace the reserved proxy hostname with your approved, container-reachable proxy. Adding an extra variable only to the shell or Compose interpolation `.env` does not ensure the shipped manifest forwards it into the application container; the override explicitly supplies it. Docker-level proxy defaults may also exist independently.

Keep `AI_API_URL`, `AI_VERIFIER_API_URL`, and, when enabled, `AI_DECISION_API_URL` pointed at their **provider endpoints**, not at the proxy. Go selects `HTTPS_PROXY` for an `https://` destination and `HTTP_PROXY` for an `http://` destination; the example's `http://` proxy URL can tunnel HTTPS using CONNECT. Add `HTTP_PROXY` under the same `environment` mapping if HTTP provider URLs must also use the proxy.

`NO_PROXY` lists direct destinations. Preserve deployment-specific exceptions and add a directly reachable provider hostname such as `models.example.com` only when that provider must bypass the proxy. Go also bypasses `localhost` and loopback IP destinations automatically. These defaults are process-wide for Go HTTP clients using the default transport; they do not provide per-model proxy isolation or configure other runtimes.

Recreate the affected application service after changing its environment, using the same deployment inputs and override files as usual:

```bash
docker compose -f docker-compose.yml -f docker-compose.proxy.yml up -d --force-recreate server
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

This recipe describes application revision `ecb645f65f46`: [base](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/examples/docker-compose.base.yml), [expert](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/examples/docker-compose.expert.yml), and [demo](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/examples/docker-compose.demo.yml) manifests; the default HTTP clients in [embedding](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/embedding/openai_provider.go), [structured assessment](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/provider/structured/openai.go), and [enabled decisions](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/provider/decision/provider.go); and Go's [ProxyFromEnvironment behavior at Go 1.27.4](https://github.com/golang/go/blob/go1.27.4/src/net/http/transport.go). Both application Dockerfiles select that Go version. Check your deployed image and matching examples; source behavior does not establish availability in an older release.

## Required Startup Settings

| Setting | Requirement |
| --- | --- |
| `POSTGRES_DSN` or PostgreSQL components | Writable single-primary database. |
| `AI_API_URL`, `AI_API_KEY` or `AI_API_KEY_FILE` | Embedding endpoint and direct or mounted-file credential. |
| `AI_API_EMBEDDING_MODEL`, `AI_API_EMBEDDING_DIMENSIONS` | Explicit model and positive compatible dimensions. |
| `AI_VERIFIER_MODEL` | Explicit assessment model. |
| `CONTROL_PORTAL_TOKEN` | Control access in the bundled setup. |

Use the environment example from the same release as your image. The
[application source example at revision `fe8852dd`](https://github.com/markhuangai/dense-mem/blob/fe8852dd718b69aa8838ef271032ff73133c76cf/examples/.env.example) shows the updated settings. Keep credentials private.

### Mounted Provider Credentials

`AI_API_KEY_FILE`, `AI_VERIFIER_API_KEY_FILE`, and `AI_DECISION_API_KEY_FILE` are alternatives to their corresponding direct variables. Each process reads each applicable file once at startup; direct-only configurations retain their existing behavior. The [implementation at revision `fe8852dd`](https://github.com/markhuangai/dense-mem/blob/fe8852dd718b69aa8838ef271032ff73133c76cf/internal/config/credential_file.go) establishes source support, not availability in an older release or deployed image. Use an image containing that revision and matching Compose files before choosing file-only credentials.

1. Follow the [worked Compose secret override at that revision](https://github.com/markhuangai/dense-mem/blob/fe8852dd718b69aa8838ef271032ff73133c76cf/examples/README.md#provider-and-local-model-setup). Supply your own host credential file, mount it as the named secret, and set the corresponding `_FILE` variable to its container path. The example targets `server` in base/expert; use `demo` for demo. Grant the non-root `densemem` user read access through the host file's ownership and permissions; file-backed Compose secrets use bind mounts.
2. Leave the corresponding direct variable empty. Store one nonempty credential of at most 8192 bytes, optionally followed by one LF or CRLF. Surrounding whitespace, embedded line breaks, NUL, and other HTTP-invalid control bytes are rejected. Mounted/projected symlinks must resolve to a readable regular file.
3. Render the override using the example's `config --quiet` command, then start the service. After rotating the host file, follow that example's service-scoped recreation command with the same environment, image pin, and Compose files: `server` for base/expert, `demo` for demo. Atomic replacement can leave an existing single-file bind mount referencing the old inode; starting a new process inside that container may still read the old credential until the application service is recreated and remounts the source.

Both sources set, unavailable/nonregular files, and malformed contents fail startup without fallback. Errors identify the variable and corrective action: choose one source, mount a readable regular file, or correct the single credential line. They omit the raw credential and file path. Role-specific requirements and inheritance are listed below; a disabled Decision provider ignores `AI_DECISION_API_KEY_FILE`.

## Listeners

| Variable | Default | Meaning |
| --- | --- | --- |
| `HTTP_ADDR` | `:8080` | Main listener. |
| `CONTROL_HTTP_ADDR` | `:8090` | Separate control listener. |
| `DENSE_MEM_PORT` | `8080` in Compose | Published main port. |
| `CONTROL_PORTAL_BIND` | `127.0.0.1` in expert Compose | Published control address; base Compose fixes loopback. |
| `CONTROL_PORTAL_PORT` | `8090` in Compose | Published control port. |

## PostgreSQL And pgvector

| Variable | Application default | Meaning |
| --- | --- | --- |
| `POSTGRES_DSN` | Empty | Full DSN; otherwise construct from components. |
| `POSTGRES_HOST`, `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB` | Required for component configuration | Connection components. |
| `POSTGRES_PORT` | `5432` | Database connection port. Expert Compose uses it as the PostgreSQL host port on loopback. |
| `POSTGRES_SSLMODE` | `disable` | Driver TLS mode; configure for deployment. |
| `POSTGRES_MAX_OPEN_CONNS` | `25` | Per-process pool bound. |
| `POSTGRES_MAX_IDLE_CONNS` | `10` | Idle pool target. |
| `POSTGRES_CONN_MAX_LIFETIME_SECONDS` | `1800` | Connection lifetime. |
| `POSTGRES_MIGRATION_TIMEOUT_SECONDS` | `0` | No overall migration deadline; positive values are limited to 86400 seconds. Shutdown still cancels. |
| `POSTGRES_SLOW_QUERY_THRESHOLD_MS` | `200` | Positive slow-query threshold. Each slower statement logs a console WARN `slow postgres query` with its `sql_fingerprint`; the operation log persists one `slow_postgres_query_summary` per fingerprint per 60-second window ([Telemetry]({{ '/Telemetry/#postgresql-load-diagnostics' | relative_url }})). |

Configure `POSTGRES_DSN` or the connection components with the provider's direct writable-primary endpoint, or a session-pooling endpoint that retains the same PostgreSQL backend for the full client connection. Transaction and statement pooling cannot supply these session semantics. PgBouncer's [pool-mode definition](https://github.com/pgbouncer/pgbouncer/blob/b7b67a18a6efdff8c9be81ec25cfce8c4d1ace48/doc/config.md#pool_mode) explains when each mode releases the backend; this requirement is not certification of every session-pooling deployment.

Dense-Mem's [Remember attempt fence](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/knowledge/postgres/remember_attempt_lock.go) holds a session advisory lock on a dedicated `sql.Conn` across transactions; [migrations](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/storage/postgres/migrator.go) and [search bootstrap](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/search/postgres/bootstrap.go) also use session locks. A separate direct migration connection alone does not make a transaction-pooled runtime safe, and successful startup does not prove backend affinity. External transaction multiplexing differs from Go's connection pool: the `POSTGRES_MAX_*` settings above do not restore backend affinity through an intermediary. These requirements describe application source `ecb645f65f46`; verify the deployed revision.

Base Compose keeps PostgreSQL on its private network. Hosted evaluation uses a temporary loopback port selected by Docker.

Use this example for a direct connection to an external writable PostgreSQL primary requiring TLS.

```dotenv
POSTGRES_DSN=postgres://example_user:example_password@db.example.com:5432/densemem?sslmode=verify-full&sslrootcert=/etc/dense-mem/certs/provider-ca.pem
```

Replace the example connection details. Percent-encode reserved password characters when assembling the URI. For example, `p@ss/word` becomes `p%40ss%2Fword`. Use the provider hostname matching its certificate. `verify-full` requires TLS and verifies the hostname and certificate chain against the provider CA bundle. See [pgx v5.13.0 TLS documentation](https://github.com/jackc/pgx/blob/v5.13.0/pgconn/doc.go#L15-L31).

A full `POSTGRES_DSN` takes precedence. `POSTGRES_SSLMODE` applies when Dense-Mem builds the URI from component variables. See [configuration loading at revision `ecb645f65f46`](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/config/config.go#L459-L468).

Supply the DSN to the application process and mount the CA bundle at its readable `sslrootcert` path. Bundled Compose services set `POSTGRES_HOST: postgres` and `POSTGRES_SSLMODE: disable`. They do not forward `POSTGRES_DSN` from the host-side `.env`. See [base Compose](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/examples/docker-compose.base.yml#L63-L68) and [expert Compose](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/examples/docker-compose.expert.yml#L118-L123).

### Compose Server Tuning

The example Compose files pass these PostgreSQL server settings to the `postgres` service. The defaults suit a small host; the starting values in `examples/.env.example` suit a dedicated host with about 8 GB of RAM. A changed value applies only after the `postgres` container is recreated.

| Variable | Server setting | Compose default | Production starting value |
| --- | --- | --- | --- |
| `POSTGRES_SHARED_BUFFERS` | `shared_buffers` | `256MB` | `2GB` |
| `POSTGRES_EFFECTIVE_CACHE_SIZE` | `effective_cache_size` | `1GB` | `6GB` |
| `POSTGRES_WORK_MEM` | `work_mem` | `8MB` | `16MB` |
| `POSTGRES_MAINTENANCE_WORK_MEM` | `maintenance_work_mem` | `128MB` | `512MB` |
| `POSTGRES_SHARED_PRELOAD_LIBRARIES` | `shared_preload_libraries` | `pg_stat_statements` | `pg_stat_statements` |
| `POSTGRES_SHM_SIZE` | Container `/dev/shm` size | `256mb` | `1gb` |

Preloading `pg_stat_statements` does not create the extension; the [Operations Runbook]({{ '/Operations-Runbook/#postgresql-statement-statistics' | relative_url }}) covers that step. These settings arrive with release v2.9.2; see [implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }}).

Startup requires a writable primary and rejects unsupported replica/distributed topology, including separate `POSTGRES_READ_DSN` configuration. Migration phase/count updates and liveness heartbeats follow the [migration observation contract]({{ '/Telemetry/#migration-observations' | relative_url }}). The image healthcheck has a 30-minute start period; extend startup/rollout grace for longer migrations. Budget connections across all replicas.

## Embedding Provider And Contract

| Variable | Application default | Meaning |
| --- | --- | --- |
| `AI_API_URL` | Required | OpenAI-compatible embedding endpoint. |
| `AI_API_KEY` or `AI_API_KEY_FILE` | Required | Direct credential or [mounted credential file](#mounted-provider-credentials). |
| `AI_API_EMBEDDING_MODEL`, `AI_API_EMBEDDING_DIMENSIONS` | Required | Model and response dimensions. |
| `AI_API_EMBEDDING_TIMEOUT_SECONDS` | `30` | Provider ceiling within operation deadline. |
| `AI_API_EMBEDDING_MAX_CONCURRENCY` | `8` | Process-wide provider concurrency. |
| `AI_API_EMBEDDING_MAX_BATCH_ITEMS` | `256` | Texts per upstream HTTP request. |

**Azure OpenAI v1 embeddings (fresh installation).** Provision a `text-embedding-3-small` deployment in Azure first. In your private deployment `.env`, replace these obvious placeholders with your resource, its deployment name, and its securely supplied static resource API key:

```dotenv
AI_API_URL=https://YOUR-RESOURCE.openai.azure.com/openai/v1
AI_API_KEY=REPLACE_WITH_YOUR_AZURE_RESOURCE_API_KEY
AI_API_EMBEDDING_MODEL=YOUR_EMBEDDING_DEPLOYMENT_NAME
AI_API_EMBEDDING_DIMENSIONS=1536
```

The deployment name may differ from `text-embedding-3-small`. Dense-Mem appends `/embeddings` and sends `Authorization: Bearer`, the deployment name as `model`, an `input` array, and `dimensions`. Use the v1 base above, without `/embeddings`, `/deployments/...`, or a dated `api-version` query. Microsoft's [v1 API lifecycle](https://learn.microsoft.com/en-us/azure/foundry/openai/api-version-lifecycle) and [embeddings REST reference](https://learn.microsoft.com/en-us/rest/api/microsoft-foundry/azureopenai/embeddings) document this API-key path; explicit dimensions require `text-embedding-3` or later models. This example does not provide Entra token refresh.

Keep assessment on a separately configured supported provider: explicitly set both `AI_VERIFIER_API_URL` and `AI_VERIFIER_API_KEY`, plus its `AI_VERIFIER_MODEL`, rather than inheriting the Azure embedding URL/key. Retain any `AI_REMEMBER_MODEL` for that assessment provider and independent Decision settings; see [Assessor](#assessor) and [Typed Decision Providers](#typed-decision-providers). This recipe covers embeddings only: Azure's [structured-output restrictions](https://learn.microsoft.com/en-us/azure/foundry/openai/how-to/structured-outputs) exclude bounds such as `maxItems` used by current assessment schemas.

For an endpoint failure, check the effective base has exactly one `/openai/v1` and no copied operation/deployment suffix. For a missing-model error, check the Azure deployment alias; for authentication denial, check the resource/key pairing privately. For a dimension mismatch, check the deployed model and returned width against `1536`; follow the existing embedding-contract warning below for an existing corpus. Do not print keys while diagnosing.

This describes the [embedding transport](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/embedding/openai_provider.go) and [provider configuration](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/config/config.go) at source revision `ecb645f65f46`; it does not establish deployed availability or live Azure validation.

An application batch preserves ordered results across upstream chunks. A failed chunk fails the whole batch; transient retries share the existing bounded retry allowance. Use 100 items where required by providers such as Workers AI BGE-M3.

Changing the configured model or dimensions is not an online vector migration. Startup checks the persisted contract. See [ANN, HNSW, And Halfvec]({{ '/ANN-HNSW-And-Halfvec/#contract-and-index-decision-guide' | relative_url }}).

For an HTTPS model endpoint signed by an operator-trusted CA, add this override to the bundled server service. Verify the public CA certificate with its issuer, save that one certificate as PEM in `./certs/model-provider-ca.pem`, and make it readable by the container's `densemem` user. A CA private key is never needed. See the [base Compose server](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/examples/docker-compose.base.yml#L56).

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

Keep the existing provider URL and credential settings. Use an `https://` endpoint whose server certificate matches its hostname. This single-file mount preserves the image's default public roots. The Alpine production image includes CA certificates, and the provider HTTP transport uses Go's default transport. See the [runtime image](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/Dockerfile#L47-L83) and [HTTP transport](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/observability/diagnostic_http.go#L33-L46).

Trust applies to Go clients using that server process's roots and is not limited to one provider or hostname. Recreate the server container after changing the certificate or mount. For an unknown issuer, check the CA file, PEM content, and readability. For a hostname mismatch, check the endpoint hostname and server certificate. Go loads additional certificate files from `/etc/ssl/certs` alongside the system bundle. See [Go's Linux root paths](https://github.com/golang/go/blob/go1.27.4/src/crypto/x509/root_linux.go) and [root loading](https://github.com/golang/go/blob/go1.27.4/src/crypto/x509/root.go#L137).

## Local Ollama For A First Memory

Use this with the fresh [base Compose quickstart]({{ '/Quick-Start/#1-pin-deployment-inputs' | relative_url }}), Docker Compose, and [Ollama installed on the Docker host](https://docs.ollama.com/quickstart). Allow enough host memory for both an embedding model and a chat model. The chat endpoint must support OpenAI-compatible `/chat/completions` with `response_format` of type `json_schema` and strict structured output; plain text or JSON mode alone is insufficient. See Ollama's [OpenAI compatibility](https://docs.ollama.com/openai) and [structured outputs](https://docs.ollama.com/capabilities/structured-outputs).

Install the two model roles on that host. These are example selections, not a current Dense-Mem quality recommendation:

```bash
ollama pull nomic-embed-text
ollama pull llama3.2
```

Replace the corresponding entries in the quickstart's private `.env` with:

```dotenv
AI_API_URL=http://host.docker.internal:11434/v1
AI_API_KEY=ollama
AI_API_EMBEDDING_MODEL=nomic-embed-text
AI_API_EMBEDDING_DIMENSIONS=768
AI_VERIFIER_API_URL=
AI_VERIFIER_API_KEY=
AI_VERIFIER_MODEL=llama3.2
AI_REMEMBER_MODEL=
```

`AI_VERIFIER_MODEL` must be the exact installed chat-model tag; change it if you pulled another model. [`nomic-embed-text`](https://ollama.com/library/nomic-embed-text) uses 768 dimensions in this example. Dense-Mem requires a nonempty compatibility key; local Ollama ignores the example `ollama` value. It is not access control for the Ollama listener.

Empty verifier URL and key reuse the embedding endpoint and key, so both roles use the same Ollama instance. Empty `AI_REMEMBER_MODEL` uses the verifier model for Remember. Remove previous remote-provider overrides for these entries from `.env`, exported shell variables, and Compose overrides; exported variables can take precedence over `.env`. Keep the quickstart's database password, control token, and image pin.

The URL is from inside the server container: `localhost` there means the container itself. Docker Desktop provides `host.docker.internal`. The base Compose file also supplies `host-gateway` for native Linux, but that alias alone cannot reach Ollama bound only to host loopback. On native Linux, configure Ollama's `OLLAMA_HOST` to a specific private Docker bridge host address reachable from the server network, and use that address in `AI_API_URL` if the alias resolves elsewhere. Restrict access to that private network with the host firewall. Keep the listener private; do not bind it to all network interfaces. See [Ollama's bind-address guidance](https://docs.ollama.com/faq#how-do-i-configure-ollama-server).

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
| Embedding response reports `expected 768 dimensions, got ...` | Check the installed embedding tag and its actual output width against `AI_API_EMBEDDING_DIMENSIONS`. Correct the pair for a fresh database; an existing database's persisted contract requires the [embedding-contract procedure]({{ '/ANN-HNSW-And-Halfvec/#contract-and-index-decision-guide' | relative_url }}), not a dimension-only edit. |
| Provider connection refused or timeout | Check the container-visible URL includes `/v1`, host alias resolution, Ollama's listening address, and private firewall reachability. A successful request from the host's loopback does not establish container access. Use the existing [operator diagnostics]({{ '/Telemetry/' | relative_url }}) to distinguish transport failures from model/schema rejection. |

This setup describes [base Compose](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/examples/docker-compose.base.yml), [configuration loading](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/config/config.go), [embedding validation](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/embedding/openai_provider.go), and [structured transport](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/provider/structured/openai.go) at application revision `ecb645f65f46`. Use matching image/example files and check your deployed revision; source support does not establish availability in an older release. This guide does not claim runtime validation against a real Ollama installation.

## Search Index Construction

Bootstrap derives strategy from dimensions and persists compatible embedding/index/projection identities. Current construction uses HNSW `m=16`, `ef_construction=64`, query bootstrap `ef_search=40`, and a 200-candidate bound; execution can raise query search breadth for that bound. These are server-owned parameters, not a public ranking mode.

Physical limits and strategies are owned by [ANN, HNSW, And Halfvec]({{ '/ANN-HNSW-And-Halfvec/' | relative_url }}).

## Assessor

| Variable | Application default | Meaning |
| --- | --- | --- |
| `AI_VERIFIER_API_URL` | Embedding base URL when unset | An explicitly set URL requires an explicitly supplied verifier credential, even when its text equals `AI_API_URL`. |
| `AI_VERIFIER_API_KEY` or `AI_VERIFIER_API_KEY_FILE` | Embedding key only when verifier URL and both verifier credential sources are unset | Direct assessment credential or [mounted file](#mounted-provider-credentials). Either source can override the key while inheriting the embedding URL. |
| `AI_VERIFIER_MODEL` | Required | Assessment model. |
| `AI_REMEMBER_MODEL` | Verifier model | Optional Remember/session model override. |
| `AI_VERIFIER_DISABLE_TEMPERATURE` | `false` | Omit the temperature argument. |
| `AI_VERIFIER_TIMEOUT_SECONDS` | `60` | Provider timeout within remaining operation/phase budget. |
| `AI_VERIFIER_MAX_CONCURRENCY` | `5` | Process-wide provider gate. |
| `AI_VERIFIER_MAX_INPUT_TOKENS` | `200000` | Complete assessment request/history bound. |
| `AI_VERIFIER_MAX_OUTPUT_TOKENS` | `65536` | Response acceptance bound. |
| `AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS` | `50000` | Candidate-context bound. |
| `AI_VERIFIER_TOKENIZER` | `o200k_base` | Accounting tokenizer. |

Set limits that the configured model supports. Bounds include schema, instructions, context, and regeneration history. Processing order and complete-response retries are defined in [Memory Write Pipeline]({{ '/Write-Pipeline/' | relative_url }}).

## Typed Decision Providers

These startup settings are independent; enabled decision providers never inherit credentials:

| Variable | Default or requirement |
| --- | --- |
| `AI_DECISION_PROVIDER` | `disabled`; supported enabled values are `openai` and `typesafe`. |
| `AI_DECISION_API_URL`, `AI_DECISION_MODEL` | Required when enabled. |
| `AI_DECISION_API_KEY` or `AI_DECISION_API_KEY_FILE` | Independent direct credential or [mounted file](#mounted-provider-credentials), required when enabled. The file is not opened when disabled. |
| `AI_DECISION_MAX_INPUT_TOKENS` | Explicit positive per-request limit when enabled. |
| `AI_DECISION_MAX_QUESTION_INPUT_TOKENS` | Explicit positive limit; OpenAI defaults it to the configured input limit. Cannot exceed request limit. |
| `AI_DECISION_TIMEOUT_SECONDS` | `10`; maximum 86400. |
| `AI_DECISION_MAX_CONCURRENCY` | `4`; maximum 128. |
| `AI_DECISION_LONG_CONTEXT_ENABLED` | `false`; TypeSafe only. |

TypeSafe configuration is capped at 64000 request / 32000 question tokens by default, or 262000 for both with explicit long-context opt-in. These are configured request ceilings, not measurements of provider capability or latency.

**Settings → Decisions** stores six independent preferences and optional input budget overrides.

| Capability | Key |
| --- | --- |
| Intake | `DECISION_DEDUPLICATION_ENABLED`, `DECISION_SECURITY_REVIEW_ENABLED`, `DECISION_CONFLICT_REVIEW_ENABLED` |
| Organization | `DECISION_TOPIC_ASSIGNMENT_ENABLED` controls assignment, consolidation, and Evidence equivalence; `DECISION_COMMUNITY_PLACEMENT_ENABLED` controls Community placement. |
| Recall | `DECISION_RECALL_RERANKING_ENABLED` |

Missing preferences default true after successful settings load. Effective enablement requires a configured Decision provider. Explicit false persists. On refresh failure the last valid snapshot is marked stale. Required work fails when no valid snapshot is available.

Set `DECISION_MAX_INPUT_TOKENS` for a request and `DECISION_MAX_QUESTION_INPUT_TOKENS` for its shared state plus one question. Each override must be a positive integer, and the question limit cannot exceed the request limit. Clearing an override restores its startup `AI_DECISION_*` value. New operations use the saved settings within five seconds.

The portal displays the effective limits and any saved value that exceeds the active provider's ceiling. Correct or clear an invalid override before starting Decision work. OpenAI's model input capacity does not establish its Decisions endpoint limit. Requests are bounded to 64 MiB, and operator diagnostics explicitly report when the 16 MiB capture limit prevents retaining a payload.

These runtime settings describe [application revision `f786f02390fb`](https://github.com/markhuangai/dense-mem/blob/f786f02390fb3c04bbb720187ac4c295932c65ee/adr/0022-authoritative-decision-api-and-runtime-token-budgets.md). Check the application revision in your deployment before using them.

## Recall Search Modes

| Startup variable | Default | Effect |
| --- | --- | --- |
| `RECALL_EXPANSION_ENABLED` | `false` | Adds bounded term and current shared Topic expansion before optional reranking. |
| `RECALL_DISABLE_QUERY_EMBEDDING` | `false` | Runs the lexical Recall arm without embedding the question. Remember still requires write embeddings. |

See [Recall Ranking]({{ '/Recall-Ranking/' | relative_url }}).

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
| `APP_TIMEZONE` | General runtime timezone, set under **Settings → General**; `Local` until changed. The startup `APP_TIMEZONE` variable is validated but does not set this key. |

Configure the model's full request context, including response headroom. Topic-vector backfill uses the active embedding contract and batches up to 256 Topics; the configured embedding provider still controls its upstream request size. Manager Save makes no embedding or Decision call. The Topic storage upgrade migrates all eight supported `ONTOLOGY_MAINTENANCE_*` settings to the corresponding `TOPIC_MAINTENANCE_*` keys. See [Topics And Organization]({{ '/Topics-And-Organization/' | relative_url }}) and [Operations Runbook]({{ '/Operations-Runbook/#topic-maintenance' | relative_url }}).

## Redis, Rate Limits, And Streams

| Variable | Default |
| --- | --- |
| `REDIS_ADDR`, `REDIS_PASSWORD` | Empty. |
| `REDIS_DB` | `0`. |
| `REDIS_TLS_ENABLED`, `DISTRIBUTED_COORDINATION_REQUIRED` | `false`. |
| `HTTP_MAX_BODY_BYTES` | `1048576`. |
| `AUTH_VERIFY_MAX_CONCURRENCY` | `8`. |
| `RATE_LIMIT_PER_MINUTE` | `100`. |
| `SSE_HEARTBEAT_SECONDS`, `SSE_MAX_DURATION_SECONDS` | `30`, `300`. |
| `SSE_MAX_CONCURRENT_STREAMS` | `10`. |

During an authenticated MCP POST event stream, a quiet tool call sends an SSE comment (`:` followed by a blank line) at the positive `SSE_HEARTBEAT_SECONDS` interval, even without a progress token. The comment keeps the connection active without reporting a processing stage or acknowledging success. Read the single terminal result or error for the outcome.

Set each proxy's idle timeout above the heartbeat interval and disable response buffering where necessary. Verify that comments pass through your proxy path. `SSE_MAX_DURATION_SECONDS` and proxy overall request limits still apply.

Check your deployment revision for POST keepalive support. See [startup defaults](https://github.com/markhuangai/dense-mem/blob/f2e5e26a9992ebba270b08d3e48729fb60756eb8/internal/config/config.go#L490-L491), [production composition](https://github.com/markhuangai/dense-mem/blob/f2e5e26a9992ebba270b08d3e48729fb60756eb8/cmd/internal/serverapp/transport_composition.go#L94-L105), [POST transport](https://github.com/markhuangai/dense-mem/blob/f2e5e26a9992ebba270b08d3e48729fb60756eb8/internal/mcp/sdk_server.go#L221-L255), and [stream duration enforcement](https://github.com/markhuangai/dense-mem/blob/f2e5e26a9992ebba270b08d3e48729fb60756eb8/internal/sse/lifecycle.go#L156-L179) at application revision `f2e5e26a9992`.

Multiple instances require shared coordination. Redis failure cannot silently switch a distributed deployment to independent process counters. Deployment procedures are in [Public HTTPS And Redis]({{ '/Public-HTTPS-And-Redis/' | relative_url }}).

## Runtime SSO, OAuth, And Private Memory

| Runtime key | Default |
| --- | --- |
| `SSO_PUBLIC_BASE_URL`, `SCIM_PUBLIC_BASE_URL`, `CONTROL_PUBLIC_BASE_URL`, `MCP_PUBLIC_BASE_URL` | Empty. |
| `SSO_ENTITLEMENT_CACHE_TTL_SECONDS` | `300`. |
| `SSO_SESSION_TTL_SECONDS` | `28800`. |
| `SSO_STATE_TTL_SECONDS` | `600`. |
| `SSO_HTTP_TIMEOUT_SECONDS` | `10`. |
| `SSO_COOKIE_SECURE` | Derived from SSO public URL; set true for public HTTPS. |
| `PRIVATE_MEMORY_RETENTION_DAYS` | `0` disables scheduled retention; allowed 0–36500. |

Use canonical origins without credentials, queries, or fragments. The MCP base permits local HTTP for localhost/127.0.0.1. SCIM/control ingress uses HTTPS. Provider secrets are environment-backed references, not exposed runtime values. See [User Portal SSO]({{ '/User-Portal-SSO/' | relative_url }}). A valid `MCP_PUBLIC_BASE_URL` can also activate built-in MCP sign-in; see [MCP OAuth authority](#mcp-oauth-authority).

## MCP OAuth Authority

Release v2.9.2 introduces the built-in MCP OAuth authorization server; see [implementation status]({{ '/Documentation-Maintenance/#implementation-status' | relative_url }}).

`MCP_PUBLIC_BASE_URL` is a runtime `app_config` key, not a startup environment variable. Edit it in the control portal under **Settings → SSO runtime → MCP public base URL**. It accepts an absolute `https` URL of up to 2048 characters, or `http` for a loopback host, with an optional canonical literal path and no credentials, query, or fragment. The saved value drops a trailing slash. The pending [application change #885](https://github.com/markhuangai/dense-mem/pull/885) narrows the path: each segment may contain only letters, digits, `.`, `_`, `~` and `-`, both when the value is saved and when stored settings load. Run the [base path upgrade check](#base-path-upgrade-check) before upgrading to an image that includes it.

One resolver selects the OAuth authority for MCP discovery:

| Condition, checked in order | Authority | RFC 9728 / RFC 8414 discovery and `/oauth/*` |
| --- | --- | --- |
| Provider list or configuration cannot be read | `unavailable` | `503` |
| An enabled SSO provider enables **Accept OAuth JWTs on MCP** | `external` | Customer IdP issuers; built-in endpoints `404` |
| An enabled protected-resource provider is invalid, including a blank issuer | `unavailable` | `503` |
| `MCP_PUBLIC_BASE_URL` is non-empty and invalid | `unavailable` | `503` |
| `MCP_PUBLIC_BASE_URL` is empty | `dormant` | `404`; API keys still work |
| `MCP_PUBLIC_BASE_URL` is valid and no external provider applies | `builtin` | Built-in authorization server is active |

An `unavailable` authority never falls back to built-in mode. Repair the invalid provider or base URL, or disable **Accept OAuth JWTs on MCP** on that provider when built-in mode is intended. External-provider settings are in [User Portal SSO]({{ '/User-Portal-SSO/#provider-fields' | relative_url }}). The control portal reports the resolved mode; see [Operations Runbook]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }}).

| Deployment detail | Requirement |
| --- | --- |
| SSO sign-in during consent | The consent page is served under the MCP origin and reads the SSO browser session. Use the same origin for `SSO_PUBLIC_BASE_URL` and `MCP_PUBLIC_BASE_URL`; otherwise only team-API-key consent works. The control status reports whether the origins match. |
| Base path | A path such as `https://memory.example.com/dense-mem` applies to discovery, `/oauth/*`, the consent redirect, and cookie paths. The `/ui` bundle still loads its assets from `/ui/` at the origin root, so a proxy that publishes Dense-Mem under a path must also serve `/ui/` at the root or rewrite it. Subpath-mounted `/ui` assets are not supported. |

### Base Path Upgrade Check

The pending [application change #885](https://github.com/markhuangai/dense-mem/pull/885) rejects a stored `MCP_PUBLIC_BASE_URL` whose path contains any other character, such as `:`, `@`, `;`, or a percent-escape. Such a path cannot be carried by the consent cookie or the consent page route. After an upgrade to an image that includes the change, loading app config fails until the value is repaired. With a decision provider configured, the server does not start.

Run this check against the database before upgrading, and repair any returned value first. `app_config` uses forced row-level security, so the check sets system mode; without it a role that is not a superuser sees no rows.

```sql
BEGIN;
SET LOCAL app.tx_mode = 'system';
SELECT value FROM app_config
WHERE key = 'MCP_PUBLIC_BASE_URL' AND value <> ''
  AND value !~* '^https?://[^/]+(/[A-Za-z0-9._~-]+)*/?$';
ROLLBACK;
```

If an upgrade skipped the check:

| State | Repair |
| --- | --- |
| The server starts (no decision provider configured) | Call `PATCH /control/api/config/sso` with `{"items":[{"key":"MCP_PUBLIC_BASE_URL","value":"<new URL>"}]}`. The control portal settings form cannot load in this state. Until the repair, built-in OAuth reports `unavailable` with `public_base_url_invalid`. |
| The server does not start (decision provider configured) | Roll back to the previous image and repair the value there. This works only when the upgrade applied no migration newer than that image; #885 adds none. As a last resort, update the row with SQL under system mode, which skips validation and audit. Expect `UPDATE 1`; `UPDATE 0` means system mode was not set. |

The startup failure logs ERROR `decision.settings.unavailable` with `reason_code=no_valid_snapshot`. A running server logs WARN `oauth authority runtime config failed` with `stage=oauth_discovery`. Both `error` fields name `MCP_PUBLIC_BASE_URL` and the rule; see [MCP OAuth diagnostics]({{ '/Telemetry/#mcp-oauth-diagnostics' | relative_url }}).

## Private Session Ingestion

`SESSION_INGEST_ENABLED` is a startup boolean, default `false`. Restart after changes. Intake reuses configured extraction/assessment, tokenizer, provider-concurrency, and embedding owners. Missing required capabilities make the tool unavailable. Disablement stops new intake while preserving compatible durable history.

## Recall Feedback

| Runtime key | Default |
| --- | --- |
| `RECALL_FEEDBACK_ENABLED` | `false`. |
| `RECALL_FEEDBACK_RETENTION_DAYS` | `30`; range 1–365. |

Feedback behavior belongs to [Recall Feedback]({{ '/Recall-Feedback/' | relative_url }}).

## Telemetry And Logging

| Startup variable | Default |
| --- | --- |
| `LOG_LEVEL` | `trace`; accepts trace/debug/info/warn/warning/error/fatal. |
| `TELEMETRY_ENABLED` | `false`. |
| `TELEMETRY_PROMETHEUS_URL`, `TELEMETRY_PROMETHEUS_JOB` | Empty. |
| `TELEMETRY_QUERY_TIMEOUT_SECONDS` | `5`. |
| `TELEMETRY_SCRAPE_TOKEN` | Required when telemetry is enabled. |

`fatal` records severity without exiting. `OPERATION_LOG_RETENTION_DAYS` is a runtime key, default 30, range 1–365. Rate-card keys are `TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS`, `TELEMETRY_COST_VERIFIER_OUTPUT_USD_PER_MILLION_TOKENS`, `TELEMETRY_COST_EMBEDDING_INPUT_USD_PER_MILLION_TOKENS`, and `TELEMETRY_COST_MODEL_PRICES_JSON`. Operational interpretation belongs to [Telemetry]({{ '/Telemetry/' | relative_url }}).

## Enterprise Exports

| Startup variable | Default or requirement |
| --- | --- |
| `OTLP_ENABLED` | `false`; requires telemetry and at least one endpoint. |
| `OTLP_TRACE_ENDPOINT`, `OTLP_METRIC_ENDPOINT` | Empty; full independent HTTP(S) destination URLs. |
| `OTLP_TRACE_HEADERS_FILE`, `OTLP_METRIC_HEADERS_FILE` | Empty; explicitly mounted JSON header files. |
| `AUDIT_EXPORT_ENABLED`, `DIAGNOSTIC_BUNDLE_ENABLED` | `false`; gate private administrative downloads. |

Destination URLs reject credentials, queries, and fragments. Header files allow at most 16 valid headers within 8192 bytes. Values participate in operational credential protection and are not exposed in config serialization. Export bounds and content contracts belong to [Telemetry]({{ '/Telemetry/#enterprise-exports' | relative_url }}).
