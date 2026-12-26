# GKE reference

Use [the common stages](../README.md) from [example](example/main.tf). This creates a regional Standard cluster with private nodes and endpoint, Dataplane V2, Workload Identity Federation, Cloud NAT, a /20 private service allocation, regional PostgreSQL 18 and Secret Manager metadata. Memorystore is a separate operator step because the Redis provider can persist the AUTH string in state.

## Inputs and access

Use a dedicated project. Enable Compute, GKE, Cloud SQL Admin, Redis, IAM, IAM Credentials, Security Token Service, Secret Manager and Service Networking APIs first. Check quota for three zones, node disks, a regional external passthrough load balancer, NAT, address space, a second SQL instance and WAL. Keep the runner in-region with private API and data routes, Cloud DNS resolution, cluster administration and separate DBA and secret-publisher permissions. Allow the provisioner to attach the dedicated node account. The runtime reader is federated directly to the named secrets. Never reuse its namespace/account pair on an untrusted cluster in this project.

Add these settings to [the site inputs](../README.md#provisioning-boundary), replacing the identifiers and build with an available REGULAR release. GKE manages subsequent channel upgrades. Budget one or two nodes **per zone** and schedule node maintenance separately from database changes.

```hcl
project            = "dedicated-project-id"
region             = "us-central1"
prefix             = "dm-unique01"
kubernetes_version = "1.35.5-gke.1234000"
dba_revision       = 1
```

Inject `TF_VAR_dba_password` as an ephemeral protected runner secret for the initial postgres DBA. Retain this in a separate administrative vault. Increment `dba_revision` on rotation. Set `PROJECT`, `REGION` and `PREFIX` to match the approved inputs. Run the common provisioning stage. Obtain cluster credentials with the internal IP from the private runner.

```sh
ops="$PRIVATE/operations.local.json"
gcloud container clusters get-credentials "$PREFIX" --project "$PROJECT" --region "$REGION" --internal-ip
gcloud redis instances create "$PREFIX" --project "$PROJECT" --region "$REGION" \
  --tier standard --size "$(jq -er .redis_gib "$ops")" --redis-version redis_7_2 \
  --network "$(jq -er .network "$ops")" --connect-mode private-service-access \
  --reserved-ip-range "$(jq -er .range "$ops")" --enable-auth \
  --transit-encryption-mode server-authentication
redis_info=$(gcloud redis instances describe "$PREFIX" --project "$PROJECT" --region "$REGION" \
  --format='json(host,port,serverCaCerts)')
REDIS_HOST=$(jq -er 'select(.port == 6378) | .host' <<< "$redis_info")
jq -er '.serverCaCerts[].cert' <<< "$redis_info" > "$PRIVATE/redis-ca.pem"
gcloud sql instances describe "$PREFIX" --project "$PROJECT" \
  --format='value(serverCaCert.cert)' > "$PRIVATE/postgres-ca.pem"
```

Use the private SQL IP with `sslmode=verify-ca` and **only that instance's dedicated CA**. Verify instance identity and private IP independently. Create the dedicated database with the postgres DBA, then follow [database bootstrap](../README.md#database-bootstrap). Create `dense-redis-ca` in `dense` from `--from-file=ca.pem="$PRIVATE/redis-ca.pem"` after namespace creation. Validate server identity and all active CA chains at the private Redis address. Trust both roots before renewal. Do not turn off hostname verification.

Keep AUTH retrieval off the terminal. With pipefail and tracing disabled, send the single-line string directly to Secret Manager. For rotation, check the upstream value is nonempty before promoting a version. A single-active-password change needs a closed maintenance window. Provision the other named secret versions with the same protected transport.

```sh
gcloud redis instances get-auth-string "$PREFIX" --project "$PROJECT" --region "$REGION" \
  --format='value(authString)' | tr -d '\r\n' | \
  gcloud secrets versions add "$PREFIX-redis-password" --project "$PROJECT" --data-file=-
```

## Install and recover

Allow DNS, private API and webhook TCP 443/10250, Google STS and Secret Manager HTTPS, and GKE metadata access from the identity controller (Dataplane V2, 169.254.169.254 TCP 80 and 8080 where required). Keep node metadata isolated. Validate access denial to unrelated secrets and workloads. Continue with [controller installation](../README.md#private-controller-stage). The operator owns DNS, the L4 LB preserves the source, and cert-manager uses HTTP-01.

Use signed external access JWTs with exact issuer, audience, subject, expiry, JWKS, permitted scopes and current team membership. Reject Google ID tokens and opaque tokens. Pin the [Google ADK adapter](../../packages/python/README.md) and bind an immutable session and exact events to the authenticated owner. Never accept a caller-selected team or replay a session with another principal.

Cloud SQL retains automatic backups and seven days of transaction logs for PITR. Restore into a separate private target. Confirm its different endpoint, dedicated CA, extensions, roles and access before issuing a matching DSN. Reconcile data before reopening. Include the managed Redis instance, service allocation, DNS, keys and billing in the teardown inventory. Redis is **outside** state. Remove it separately only after explicit approval and before retiring private services access. Both API and IaC deletion protection guard Cloud SQL.
