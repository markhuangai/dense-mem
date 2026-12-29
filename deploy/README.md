# Kubernetes cloud references

Use a **dedicated** account and cluster. These source examples have no live deployment or performance evidence. They do not run during an image build. No reference has been released or certified. Start with the [GKE](gke/README.md), [EKS](eks/README.md) or [AKS](aks/README.md) directory. Each example calls its parent infrastructure module and the shared [platform module](platform/main.tf). For an existing cluster, start with the [chart](../charts/dense-mem/README.md).

## Provisioning boundary

Pin both modules to one reviewed Git commit by checking out the entire tree. Use OpenTofu 1.11+ with ephemeral and write-only support. Review provider signatures and retain the dependency lock in your deployment repository. Review upgrades one provider or controller at a time against its release notes, supported Kubernetes versions, CRDs, regional capacity and a protected plan. Apply CRD upgrades separately where required by Helm. Never allow an upgrade plan to replace live stores.

The example directory is the working directory for the commands below. Prepare an encrypted, access-controlled and locked remote backend with versioned recovery before initialization. Keep private inputs, state, locks for your environment, receipts and kubeconfig outside this repository. Use a private runner with short-lived credentials and no shell tracing, provider debugging, environment dumps or captured secret output. Restrict access to cloud IAM, state history, backups and Kubernetes admission and audit logs. Plans can contain sensitive metadata even when output values are safe.

Set `PRIVATE` to an existing protected directory outside the checkout with mode 0700. Set `CLOUD` to `gke`, `eks` or `aks`. Use Bash with `set -euo pipefail` and `umask 077`. Put the provider's nonsecret inputs in `$PRIVATE/site.tfvars` and include this site block with a real domain and reachable mailbox.

```hcl
site = {
  domain     = "memory.example.org"
  email      = "ops@example.org"
  production = false
  replicas   = 2
}
```

The shared platform module pins the packaged chart and production image independently. Override `site.chart_version`, `site.image_tag` and `site.image_digest` together only after checking the actual artifacts. `site.monitor` is optional. Supply `{ namespace, name, instance, release }` for an existing monitoring stack, a separate scrape credential and matching CRDs. Reserve 2–6 replicas. Each cloud module accepts `network_octet` (the second octet of an unused 10.x.0.0/16), `size` (small or medium) and `retention_days` (7, 14, 28). Override defaults in its module call. Choose a globally unique `dm-` prefix with 5–12 lowercase alphanumerics. Avoid overlapping runner and peering routes.

```sh
tofu init
tofu plan -var-file="$PRIVATE/site.tfvars" -out="$PRIVATE/infra.tfplan"
# Review the protected plan and the exact account, region, prefix and resource IDs.
tofu apply "$PRIVATE/infra.tfplan"
tofu output -json operations > "$PRIVATE/operations.local.json"
tofu output -json platform > "$PRIVATE/platform.local.json"
```

Supply the same ephemeral inputs at plan and apply through the protected runner. Refresh the two outputs after each apply. Stop before Kubernetes setup until private DNS, nodes, API access, credential ownership and data services are ready. The runner may need a separate private subnet or peering into the new network. Permit node pulls from GHCR and the controller registries, cluster DNS, control plane and admission traffic, HTTPS to model APIs, the IdP and JWKS, and provider-specific identity endpoints. Do not grant application pods the runner's credentials or access to node identities.

## Database bootstrap

Connect directly to the private primary over verified TLS as the managed DBA on the runner. Create dedicated database `dense` as the DBA if the provider did not create it. In **that database** run the following once. Keep other tenants and untrusted users out of this database. Verify the managed extension versions support the release's vector types, indexes and operators.

```sql
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE ROLE dense_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT CONNECT, CREATE, TEMPORARY ON DATABASE dense TO dense_app;
GRANT USAGE, CREATE ON SCHEMA public TO dense_app;
```

Set a random SCRAM password privately with `\password dense_app` in a secured psql session. Verify the login does not own the database, has no privileged memberships, and can own and migrate its own tables with forced RLS. Never give it a managed administrator role. Use the same role for subsequent migrations. Keep privileged credentials out of the runtime store.

Prepare one pgx DSN with the correctly escaped `dense_app` login and password, direct primary, port 5432, `dbname=dense`, the provider's SSL mode and `sslrootcert=/etc/dense/postgres-ca/ca.pem`. Place it directly in the runtime store. No proxy, reader endpoint or transaction pooler. Budget at least `(replicas + 1) × (max_open_conns + 2)` connections plus DBA, reserved and recovery slots. Two replicas at the chart default need at least 81 before reserves. Reduce the pool and lock concurrency or increase the SKU before scaling.

## Private controller stage

Use the named namespaces below in a new cluster. Protect the namespaces and the `runtime-reader` account from untrusted pod, TokenRequest, SecretStore, ExternalSecret and Ingress creation. Restrict controller RBAC and network peers, including any additional tenants or monitoring add-ons. The app account has no token. The separate reader is federated for External Secrets. The operator controls namespace access and can mint tokens there, so keep this namespace dedicated.

```sh
platform="$PRIVATE/platform.local.json"
for ns in dense edge cert-manager external-secrets; do kubectl create namespace "$ns"; done
kubectl apply -f ../../platform/policies.yaml
if [[ "$CLOUD" == aks ]]; then
  kubectl apply -f ../application-egress.yaml
fi
kubectl -n dense create configmap dense-postgres-ca --from-file=ca.pem="$PRIVATE/postgres-ca.pem"
helm repo add external-secrets https://charts.external-secrets.io
helm repo add jetstack https://charts.jetstack.io
helm repo add traefik https://traefik.github.io/charts
```

Complete the [EKS controller stage](eks/README.md#before-installing-the-gateway) now for AWS. On Azure, confirm [node identity isolation](aks/README.md#node-identity-isolation) before starting any server. Prepare the provider-specific runtime secrets and CA mounts before continuing. Use `operations.secret_ids` to map the [fixed keys](../charts/dense-mem/README.md#before-installation) to plain secret strings. Never supply a JSON envelope for a single credential. If you add optional verifier, Decision, export or SSO credentials, extend the named store grants and ExternalSecret key mapping in the same reviewed operator configuration. Keep DBA material separate.

```sh
cert_options=()
eso_options=()
if [[ "$CLOUD" == eks ]]; then
  cert_options=(-f ../webhook-ports.yaml)
  eso_options=(-f ../eso-ports.yaml)
fi
helm install certificates jetstack/cert-manager -n cert-manager --version v1.22.0 \
  --set crds.enabled=true "${cert_options[@]}" --wait --timeout 10m
helm install secrets external-secrets/external-secrets -n external-secrets --version 3.0.0 \
  -f ../../platform/external-secrets.yaml "${eso_options[@]}" --wait --timeout 10m
jq -e '.secrets' "$platform" | kubectl apply -f -
kubectl -n dense wait --for=condition=Ready secretstore/runtime --timeout=5m
kubectl -n dense wait --for=condition=Ready externalsecret/dense-runtime --timeout=5m
jq -e '.gateway' "$platform" > "$PRIVATE/gateway.local.json"
helm install edge traefik/traefik -n edge --version 43.4.0 \
  -f ../../platform/traefik.yaml -f "$PRIVATE/gateway.local.json" --wait --timeout 15m
kubectl -n edge get service
```

Wait for `externalsecret/dense-scrape` too if enabled. Check the three gateway pods span nodes and the LB has healthy local backends. The gateway binds 80 and 443 with an unprivileged pod-local port range. Keep access logging and buffering off and accept no caller-supplied forwarding chain. Restrict administration of the edge namespace. Only cert-manager may attach a temporary challenge route to `web`. Require `websecure` for all other routes and audit every Ingress and default backend.

## Certificate and server stage

Point public DNS at the service IP or LB hostname. Verify every A and AAAA answer from the Internet and from the controller. Leave only the challenge path available on 80 during issuance and renewal. No permanent HTTP route, redirect or DNS write grant. Allow cert-manager DNS, API, ACME HTTPS and HTTP self-checks. Permit gateway TCP 8089 to labeled solver pods. If internal loopback fails, check NAT hairpin, split DNS and local health checks. Resolve the same hostname internally to the gateway Service on port 80 if needed, keeping external DNS on the LB. Check the temporary Ingress entrypoint and solver endpoints.

```sh
jq -e '.certificates' "$platform" | kubectl apply -f -
certificate=$(jq -er '.values.ingress.tlsSecret' "$platform")
kubectl -n dense wait --for=condition=Ready "certificate/$certificate" --timeout=15m
```

First use the staging issuer. After successful challenge, set `site.production=true`, review and apply again, refresh outputs and repeat the certificate step. The two issuers use independent accounts and Secrets. Check `dense-tls-public`, SAN, chain, expiry and renewal time. Keep the staging Secret out of public routes. On renewal check the new serial at every gateway and alert before expiry.

```sh
chart="$PRIVATE/dense-mem-$(jq -er '.chart_version' "$platform").tgz"
helm package ../../../charts/dense-mem --destination "$PRIVATE"
values="$PRIVATE/values.local.json"
if [[ "$CLOUD" == gke ]]; then
  jq -e --arg host "${REDIS_HOST:?set the private Memorystore host}" '.values | .redis.host=$host' "$platform" > "$values"
else
  jq -e '.values' "$platform" > "$values"
fi
replicas=$(jq -er '.replicas' "$platform")
```

For EKS, complete the [strict-mode transition](eks/README.md#before-installing-the-gateway) with these values before starting any server pods. On all platforms verify the production certificate is Ready and the chart and image pins match the recorded artifacts.

```sh
helm install dense "$chart" -n dense -f "$values" --wait --timeout 90m
kubectl -n dense port-forward --address 127.0.0.1 service/dense-control 8090:8090
```

Use private Control for onboarding. Set `PUBLIC_BASE_URL` to the exact HTTPS origin, configure employee OIDC and active membership, team and model access. Use Dense-Mem OAuth or a team key for MCP. Check the [offline migration steps](../migrations/postgres/README.md) before upgrading. Close the tunnel. Confirm migrations, Redis, identity, backup and monitoring before scaling. Check all external secret and certificate conditions again before opening ingress.

```sh
helm upgrade dense "$chart" -n dense -f "$values" --set replicas="$replicas" --wait --timeout 90m
helm upgrade dense "$chart" -n dense -f "$values" --set replicas="$replicas",ingress.enabled=true --wait --timeout 90m
```

Use the [replacement and recovery procedures](../charts/dense-mem/README.md#planned-replacements) for every change. Keep DNS and TLS stable during restore. Recheck the destination's certificate, role, private endpoint and data first. Protect the recovery copy and prevent client writes until cutover. After reopening writes, repair forward.

## Evidence before adoption

The future `helm_multi_replica`, `gke_reference`, `eks_reference` and `aks_reference` drills are unregistered and outstanding. Require branch and merged SHA evidence, chart lint and rendered negative cases, provider validation and private plan review, a disposable installation, cross-team and private-path denial, in-flight replacement, telemetry-disabled diagnosis, credential rotation, renewal, outages, offline migration, compatible recovery and isolated restore. Capture sanitized receipts and explicit cleanup approval. A successful template or infrastructure plan cannot prove these behaviors. Performance comparisons and any evaluation require separate authorization and the approved hosted route.

Keep services protected by default. Inventory exact account, region, prefix, IDs, owned snapshots, DNS, controllers, external data and retained keys. Reject ambiguous or shared targets. Obtain separate authorization before changing safeguards or removing **any** resource. With that authority, close routes, drain and stop writers, verify a restorable backup, remove load balancers before their controllers, then retire the reviewed resource list. Confirm residual cost and retention with the account owner. Never use a blanket destroy against a shared environment.
