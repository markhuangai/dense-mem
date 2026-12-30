# Dense-Mem Helm chart

Chart **0.1.0** is a source reference for Helm 3.17+ or 4 and Linux Kubernetes 1.30+. Use an enforcing CNI and a dedicated namespace. There is no bundled database, ingress controller, migration job, HPA or chart repository. Live installation and recovery evidence is outstanding. For managed infrastructure start in [deploy](../../deploy/README.md).

## Before installation

Use the production GHCR manifest for `v2.9.9` at the digest in [values.yaml](values.yaml). Pin chart version and image tag **and digest** independently. The digest wins during a pull. Record source SHA, package checksum, image index digest and actual platform image. Review compatibility and recheck the registry signature/provenance available to your organization before changing either pin. From a clean checkout, package into a protected directory outside the repository.

```sh
helm package charts/dense-mem --destination "$PRIVATE"
```

Create namespace `dense` and apply a namespace-wide deny ingress policy before placing workloads there. The [cloud policies](../../deploy/platform/policies.yaml) include this rule. Restrict who can edit policies, labels, pods, routes and ServiceAccounts. Policies are additive. Check for broader allows and host-network bypasses. Keep API access private, encrypt Secrets at rest and restrict read, exec, port-forward and token creation permissions. Bind no cloud permissions to the server account.

Prepare a writable PostgreSQL primary and trusted roots using [database bootstrap](../../deploy/README.md#database-bootstrap). No read DSN, transaction pooling or standby is supported. Use Redis DB 0 on a single authenticated TLS primary with a certificate matching `redis.host`. Store its port separately. No schemes, userinfo, passwords or paths in the host. Require authentication on the server and provision a different, **nonempty** random value for every credential. Key presence alone cannot verify content.

| Existing object | Required keys or content | Startup input |
| --- | --- | --- |
| ConfigMap `dense-postgres-ca` | `ca.pem` with all trusted PostgreSQL roots | DSN `sslrootcert=/etc/dense/postgres-ca/ca.pem` |
| ConfigMap in `redis.caConfigMap` | Optional PEM files for private Redis roots | `SSL_CERT_DIR` adds this directory to system trust for the process |
| Secret `dense-runtime` | `postgres-dsn`, `embedding-key` | `POSTGRES_DSN_FILE`, `AI_API_KEY_FILE` |
| Same Secret | `control-token` and, in distributed mode, `redis-password` | `CONTROL_PORTAL_TOKEN`, `REDIS_PASSWORD` |
| Same Secret | `verifier-key` and `verifier-headers` when their switches are on | `AI_VERIFIER_API_KEY_FILE`, `AI_VERIFIER_HEADERS_FILE` |
| Same Secret | `decision-key` for an enabled API-key provider | `AI_DECISION_API_KEY_FILE` |
| Same Secret | `trace-headers` or `metric-headers` when selected | `OTLP_TRACE_HEADERS_FILE`, `OTLP_METRIC_HEADERS_FILE` |
| Same Secret | Each name in `secrets.ssoClients`, e.g. `DENSE_SSO_STAFF_SECRET` | Matching environment name entered under Client secret env in Control |
| Secret `dense-scrape` | `token` whenever telemetry is enabled | `TELEMETRY_SCRAPE_TOKEN` and optionally ServiceMonitor Bearer authorization |
| TLS Secret in `ingress.tlsSecret` | Existing valid certificate and private key for `ingress.host` | Ingress only |

The runtime and scrape Secret names are configurable. Keep the latter separate so the metrics operator never needs Control or provider keys. Never put literal credentials in values, release history, annotations, ConfigMaps, command arguments, route URLs or model names. Protect SSO secrets separately. Startup credential protection does not discover arbitrary SSO variables. Revoke sessions and rotate compromised credentials at their owners.

Mount one line per DSN or model key, at most 8192 bytes excluding a final LF or CRLF. Avoid surrounding whitespace. Header files contain one JSON object of at most 8192 bytes and 16 headers. The verifier requires an explicit URL and its own key for custom headers. Omit authorization, cookies, proxy/forwarding and other reserved headers. An empty verifier URL inherits the embedding endpoint and ordinarily its key. See the [credential reader](../../internal/config/credential_file.go) and [verifier rules](../../internal/config/verifier_headers.go).

## Configure and install

Create `$PRIVATE/values.local.yaml` outside this tree. For example, after installing the edge controller and certificate, start with routing disabled.

```yaml
redis:
  host: primary.cache.example.org
  port: 6379
peers:
  gateways:
    - {namespace: edge, name: traefik, instance: edge}
ingress:
  host: memory.example.org
  tlsSecret: dense-tls-public
```

The [closed schema](values.schema.json) requires the Redis host in normal mode. Keep schema validation enabled. `settings` maps directly to the [YAML v2 reader](../../internal/config/yaml.go), with the same nested keys for pools, lock concurrency, migration timeout, slow queries, timezone, HTTP/SSE limits, embedding, verifier and Remember models, Decisions, session intake, recall, telemetry, OTLP and exports. Review provider limits in [decision.go](../../internal/config/decision.go). Keep dimensions and tokenizer compatible with existing data. Managed identity Decisions and ZITADEL-specific bindings are outside this chart.

Before upgrading to this chart, remove `prometheus_url`, `prometheus_job` and `query_timeout_seconds` from `settings.telemetry` in supplied and saved values. Inspect `helm get values dense -n dense` privately and carry forward the other overrides in a reviewed values file. Use `--reset-values -f "$values"` with that complete file. Avoid `--reuse-values` with stale keys. The schema rejects them even when blank or telemetry is disabled. The new defaults change the ConfigMap checksum and can restart all pods under `Recreate`. Schedule downtime and check readiness and scraping afterwards. Verify the selected image separately. Server-side query removal requires a build containing [#1190](https://github.com/markhuangai/dense-mem/issues/1190).

The chart now omits `settings.memory.auto_write_confidence_threshold` by default. An explicit value for that field remains valid. Removing the default can change the ConfigMap checksum and restart pods on upgrade.

`DENSE_MEM_CONFIG_FILE` points to a checksummed nonsecret ConfigMap limited to 64 KiB. YAML wins over environment even for an empty value. File and environment credentials are deliberately absent from YAML. The chart fixes root hosting, `HTTP_ADDR=:8080`, private `control.http_addr=:8090`, INFO by default and distributed coordination when Redis is selected. Never skip schema checks or inject environment overrides. Use CPU units or millicores and Mi/Gi memory quantities. Keep requests within limits. Check capacity across hosts and zones including a terminating pod.

```sh
chart="$PRIVATE/dense-mem-0.1.0.tgz"
values="$PRIVATE/values.local.yaml"
helm install dense "$chart" -n dense -f "$values" --wait --timeout 90m
kubectl -n dense port-forward --address 127.0.0.1 service/dense-control 8090:8090
```

Sign in at `http://127.0.0.1:8090/` from the authorized workstation. Set `PUBLIC_BASE_URL` to the public HTTPS origin in Control, configure identity and verify team access. Close the tunnel. Once the database and Redis are healthy, use the same package and complete values to scale, then enable ingress. Check the proposed release changes before every upgrade.

```sh
helm upgrade dense "$chart" -n dense -f "$values" --set replicas=2 --wait --timeout 90m
helm upgrade dense "$chart" -n dense -f "$values" --set replicas=2,ingress.enabled=true --wait --timeout 90m
```

Use a gateway that enforces TLS and preserves unbuffered requests and streams. Only named gateway peers may reach port 8080. Each peer matches a namespace name and both `app.kubernetes.io/name` and `app.kubernetes.io/instance` labels. Verify actual pod labels. Empty peer lists grant nothing. Route only the five prefixes in [ingress.yaml](templates/ingress.yaml), without rewrites. Never expose the backend Service directly. Require the same restrictions at any alternative gateway. No controller route for probes, transfer, SCIM, Control or metrics.

Enable `settings.telemetry.enabled` only with a scrape token. For scraping, set `peers.monitors`. Install the monitoring.coreos.com ServiceMonitor CRD and select `serviceMonitor.release` in your Prometheus configuration before enabling `serviceMonitor.enabled`. Restrict metrics operator permissions to the scrape Secret. Allow administrators through `peers.administrators` only on an approved private path. Both peer types reach 8090 at L4. Verify the scrape token receives no Control privilege. OTLP requires telemetry and at least one HTTPS endpoint. Attach each header file only to its intended endpoint. Protect backend traffic with trusted private networking or transparent transport encryption.

## Planned replacements

Roll one unchanged Redis-backed pod at a time. For a single replica schedule downtime and use the offline procedure instead. Capture protected logs from all affected pods first. Pause concurrent maintenance and identify a Ready, serving pod in this release.

```sh
kubectl -n dense get pods -l app.kubernetes.io/instance=dense -o wide
kubectl -n dense get pdb dense -o yaml
kubectl -n dense get endpointslice -l kubernetes.io/service-name=dense -o yaml
kubectl -n dense get endpointslice -l kubernetes.io/service-name=dense-control -o yaml
```

**Before withdrawal**, confirm the PDB has observed its current generation and `status.disruptionsAllowed` is at least one. Verify another Ready, serving, nonterminating pod appears in both Services and is healthy at the gateway. Check the remaining pods can carry the load. Stop if any check fails. Set `POD` to the selected pod name and record its UID and IP.

```sh
POD_UID=$(kubectl -n dense get pod "$POD" -o jsonpath='{.metadata.uid}')
kubectl -n dense get pod "$POD" -o wide
kubectl -n dense label pod "$POD" dense-mem.io/serving-
kubectl -n dense get endpointslice -l kubernetes.io/service-name=dense -o yaml
kubectl -n dense get endpointslice -l kubernetes.io/service-name=dense-control -o yaml
```

The label selects **Services only**. It never releases the pod from its Deployment, PDB or NetworkPolicy. Wait until both EndpointSlices and every gateway backend omit the IP. Drain keep-alive traffic, direct connections, streams and in-flight requests. Allow the full 180-second Remember budget after withdrawal and the configured stream duration. Confirm completion through protected connection and request records.

Monitor remaining capacity throughout the drain and repeat the prechecks before eviction. **Abort immediately** if capacity disappears, the drain is uncertain or eviction is refused (including HTTP 429). If the original UID is still Ready and not terminating, run `kubectl -n dense label pod "$POD" dense-mem.io/serving=true --overwrite` immediately and confirm both Services and the gateway have it back. Otherwise escalate the loss of capacity. Wait for recovery before restarting the procedure. Never force deletion.

Only after drain and successful capacity checks, evict with the recorded UID as a precondition. Continue to the waits only if eviction succeeds.

```sh
kubectl create --raw "/api/v1/namespaces/dense/pods/$POD/eviction" -f - <<EOF
{"apiVersion":"policy/v1","kind":"Eviction","metadata":{"namespace":"dense","name":"$POD"},"deleteOptions":{"preconditions":{"uid":"$POD_UID"}}}
EOF
kubectl -n dense wait --for=delete "pod/$POD" --timeout=5m
kubectl -n dense rollout status deployment/dense --timeout=90m
```

Confirm a new UID, readiness, endpoints, authentication and successful new backend connections before continuing. Shutdown allows 10 seconds preStop inside 75 seconds total. Unknown Remember outcome requires replay of the same request and key. An external Secret or CA change has no template checksum. Stage overlapping trust and credentials, wait for sync, replace pods and verify fresh connections before removing old material. For single-valued credentials without overlap, use the offline procedure.

Only use `coordination: fenced-local` with one replica, no Redis host/CA and a single isolated writer. Prevent independent scaling and eviction. Suspend reconciliation, scale to zero, wait for termination and fence uncertain nodes before starting another process. Recreate alone cannot prevent overlap on manual eviction. Never use rollout restart.

## Offline changes and recovery

Close admission and drain every pod before any template or configuration change. Recreate incurs downtime. For any version change, follow [offline upgrades](../../adr/architecture.md#offline-upgrades). Suspend reconcilers, stop every writer, scale to zero and verify sessions and quiescence. Restore-test a matching backup in isolation first. Populated sources before v2.8.0 must complete the released v2.8.0 transition. Before starting a v3 image, bring older databases to the verified [v2.9.9 checkpoint](../../migrations/postgres/README.md#v3-installer) with the pinned v2 images. Upgrade with `replicas=1,ingress.enabled=false` and a reviewed full values file. Keep ingress and clients closed. The server acquires the migration lock itself.

Startup allows the finite migration timeout (1–86400 seconds, default 3600) plus two 300-second windows and an immediate first health check. Set Helm wait beyond migration + 1200 seconds, allowing extra image pull, scheduling and shutdown time. The 90-minute example uses defaults. Investigate timeouts through pod events and protected phase, lock, disk, WAL and checkpoint logs. Resolve blockers and resume offline. Never launch a competing migrator.

Check readiness, counts, retained Evidence, receipts, access and search before scaling and reopening. Before new writes only, reinstall a previous compatible chart/image with an accepted schema history, or restore the verified database with its matching binary. No automatic Helm rollback or down migration. After new writes, repair forward. See [pending deployment evidence](../../deploy/README.md#evidence-before-adoption).
