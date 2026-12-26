---
title: "Public HTTPS And Redis"
permalink: "/Public-HTTPS-And-Redis/"
legacy_source: "Public-HTTPS-And-Redis.md"
workflows: ["deploy"]
---

# Public HTTPS And Redis

For Kubernetes, follow [the cloud gateway and issuance stages]({{ '/Cloud-Deployment-References/#install-in-stages' | relative_url }}). Only active HTTP-01 challenges use port 80. Keep the private Control and metrics Service outside every public route. Require a TLS Redis primary with authentication before a second replica can start. Keep local coordination fenced to one isolated process.

The YAML quickstart binds locally. Add a TLS ingress for public access and
configure shared Redis coordination before starting a second server.

Exact setting names/defaults are in [Configuration]({{ '/Configuration/' | relative_url }}).

## Network Boundary

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart LR
  Internet["MCP clients/user browsers"] --> DNS["DNS"]
  DNS --> Edge["TLS ingress<br/>limits and headers"]
  Edge --> Main["Dense-Mem main :8080"]

  Main --> PG[("PostgreSQL + pgvector private")]
  Main --> Redis[("Redis private")]
  Main --> AI["Provider HTTPS"]

  Operator["Private operator"] --> Control["Control :8090"]
  Prom["Private Prometheus"] --> Metrics["Control /metrics"]
```

Only the intended main routes are public. Control, metrics, PostgreSQL, Redis,
and Docker administration remain private.

## HTTPS

Put a TLS ingress in front of the main listener. For example, a Traefik
file provider on the same private Compose network can route to
`http://server:8080` without access to the Docker socket. Configure the
public domain and certificate renewal at the ingress.

Protected requests may carry an MCP or user-portal API-key bearer credential,
an opaque user-portal API-key session cookie, or a user-portal SSO session
cookie. Do not expose plain HTTP outside loopback/private networks.

An ingress route matches the configured host and forwards the original
request path to the Dense-Mem listener on port `8080`; it must not strip or
rewrite `/ui` or `/ui/api`. The portal cookies are host-only. API-key session
cookies are scoped to `/ui` and SSO session cookies to `/`, so a custom domain
works without a cookie `Domain` override. Set the
runtime `SSO_COOKIE_SECURE` setting to `true` for the HTTPS custom-domain
deployment. The setting is PostgreSQL-backed and changed through the private
control portal.

Public edge controls include:

- request rate/burst
- body size
- in-flight requests
- TLS/protocol/cipher policy
- security headers
- timeouts
- access-log redaction

They are defense in depth; application authentication, scopes, RLS, and
team-scoped full-text/vector/topic reads remain required.

## Forwarded Client IP

Dense-Mem extracts the first client address from `X-Forwarded-For` on its main,
control, and metrics listeners. The deployment ingress must overwrite and
validate that header before forwarding requests. Dense-Mem intentionally does
not maintain a trusted-proxy CIDR allowlist: operators own the proxy trust
boundary, and automatic security bans are applied to the resulting real client
IP rather than a changing pod or proxy address.

## Public Surface

| Surface | Public? |
| --- | --- |
| `/mcp`, `/mcp/c/{alias}` | only intentionally over HTTPS |
| `/.well-known/oauth-protected-resource*`, `/.well-known/oauth-authorization-server*`, `/oauth/*` | when MCP OAuth discovery or built-in sign-in is used |
| `/scim/*` | only for a configured directory connector |
| `POST /instance-transfer/v1` | only for an operator-authorized transfer on a deployment containing the feature |
| `/ui` and its first-party browser handlers | only for authenticated users when intended |
| `/health` | according to ingress/orchestrator policy |
| `/ready` | usually internal load-balancer probe |
| control `:8090` | no |
| `/metrics` | no |
| PostgreSQL/Redis | no |

Ingress allowlists should expose only the selected MCP, user-portal, transfer and probe
surfaces. Publish both the resources below the configured public base and their advertised well-known discovery URLs at the origin. During upgrade, remove the retired team-ID MCP path from ingress after clients move. Keep the control listener private. [Public URL upgrade procedure]({{ '/Configuration/#base-path-upgrade-check' | relative_url }})

## Team Transfer Ingress

On releases containing team transfer, B connects directly to A's regular HTTPS listener. Forward only `POST /instance-transfer/v1` under the source base reviewed in both portals. For an external base such as `https://memory.example.com/lab`, forward `/lab/instance-transfer/v1` to `/instance-transfer/v1` on A. Keep the control listener private. B needs no inbound transfer route or callback.

The source must use a DNS hostname, trusted HTTPS and port 443. B validates resolved addresses on every connection and rejects private, loopback, link-local and other special ranges. A redirect, interactive gateway challenge, invalid certificate or missing ingress rule blocks preflight. Portal access alone does not prove B can reach the transfer route.

Retain the application body limit and allow bounded responses and request deadlines. Configure edge logs to omit request and response bodies, and overwrite forwarded client-address headers. The application authenticates pinned peers and encrypts the recipient payload independently of ingress TLS. Existing MCP, control, OAuth, cookie, API-key and SCIM credentials do not authorize the transfer route. The [transfer procedure]({{ '/Operations-Runbook/#transfer-a-team-between-installations' | relative_url }}) covers pairing and confirmation.

## Redis Decision

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TD
  Count{"Dense-Mem server processes"} -->|one| Optional["Redis optional"]
  Optional --> Local["No redis.addr<br/>intentional in-process coordination"]
  Optional --> Distributed["redis.addr<br/>distributed coordination"]
  Count -->|"two or more"| Required["Redis required and<br/>coordination.distributed_required set to true"]
  Required --> Health{"Redis healthy?"}
  Health -- No --> NotReady["Fail readiness/drain"]
  Health -- Yes --> Distributed
```

Redis coordinates:

- rate-limit counters
- SSE concurrency
- bounded wakeups/leases/cleanup coordination
- coordination through the implemented distributed ports

Rate-limit policy remains in the access application boundary. Redis implements
the distributed coordination port when replicas require it; a single process
may use the equivalent in-process implementation. Neither coordination backend
authenticates callers, chooses a team, or becomes the source of identity,
credential, session, or audit truth.

Redis never owns:

- evidence or ingests
- occurrences, source revisions, and lifecycle records
- Topics, memberships, equivalence, and publication history
- verifier/submission assessment decisions
- terminal write results and durable background operations
- API keys/audit

Compose Redis healthchecks authenticate with `REDISCLI_AUTH` so the password is
not placed in the `redis-cli` argument list. Keep the healthcheck and server
credentials in the same secret-manager scope.

PostgreSQL remains the authoritative workflow and knowledge ledger. Redis loss does not remove
memory.

## Single Instance

Leaving `redis.addr` empty is a valid intentional mode for one server process.
`GET /health` returns `200` with `"degraded": true` and the reason
`in-memory backend: no cross-instance rate limiting or session cleanup`.
That is the expected report for an intentional single-process deployment.

Do not add a second process until all coordination contracts use a shared
backend.

## Replicas

Configure each replica in `config.yaml`. Use the same private Redis endpoint, credentials and TLS policy across the deployment.

```yaml
redis:
  addr: redis:6379
coordination:
  distributed_required: true
```

All replicas use:

- the same Redis deployment/key namespace policy
- consistent rate/SSE/provider limit config
- the same PostgreSQL/pgvector/embedding contracts
- unique process identity for leases/telemetry
- readiness that fails when distributed coordination is unavailable

Never let one replica use Redis while another uses local counters.

## Redis Security

- private network only
- authentication and TLS for untrusted networks
- dedicated logical key prefix/instance
- no public port
- eviction policy compatible with coordination TTLs
- bounded key TTLs
- do not log values/secrets
- monitor memory, latency, errors, and evictions

A Redis database number is not a strong tenant boundary. Keys still include
purpose/team where applicable, and application authorization happens first.

## Failure Sequence

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TD
  Failure["Redis error"] --> Required{"Distributed required?"}
  Required -- Yes --> Drain["Mark not ready; stop accepting<br/>coordination-sensitive traffic"]
  Required -- No --> Single{"Exactly one process and<br/>local mode configured?"}
  Single -- Yes --> Local["Continue intentional local mode"]
  Single -- No --> Unsafe["Restore Redis or scale down"]
```

A running distributed instance must not silently switch to local counters after
Redis loss.

## Checks

```bash
docker compose ps
docker compose logs --since=15m server
curl -fsS https://dense-mem.example.com/health
curl -fsS https://dense-mem.example.com/ready
```

Verify:

- certificate/hostname and HTTP-to-HTTPS behavior
- control/metrics/data ports are unreachable publicly
- current `tools/list` routes/tools work
- wrong/missing keys fail safely
- body/rate/in-flight limits
- Redis outage drains replicas
- no knowledge is lost after Redis restart
- submission/search/recall continue after coordination recovery

## Risks And Mitigations

| Risk | Concrete failure mode | Mitigation |
| --- | --- | --- |
| Control listener exposed | public caller gains cross-team operations | separate private listener/ingress and network policy |
| Plaintext bearer key | key captured outside loopback | HTTPS-only public edge |
| Redis becomes memory store | Redis restart removes Evidence/submission state | coordination-only interfaces and persistence tests |
| Silent replica fallback | global limits split per process | distributed-required readiness |
| Wildcard route exposes compatibility/admin | ingress publishes unintended path | explicit route allowlist and external scan |
| Proxy logs secrets | Authorization header appears in access logs | header redaction and log validation |

## Acceptance Invariants

1. only intended main routes are public
2. control/metrics/data stores remain private
3. every public protected request uses HTTPS
4. replicas require shared coordination
5. Redis contains no canonical memory
6. Redis outage cannot silently weaken multi-instance guarantees
