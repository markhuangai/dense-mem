# AKS reference

Use [example](example/main.tf) in an isolated subscription. Register ContainerService, Network, ManagedIdentity, DBforPostgreSQL, Cache and KeyVault providers. Confirm quota in three zones for VMs and managed disks, PostgreSQL 18 zone redundancy, NAT and LB addresses, private endpoints and [Managed Redis](https://learn.microsoft.com/azure/redis/private-link). Require HA Balanced_B5 with preview **NoCluster**, encrypted client traffic, access keys and API 2025-07-01. Stop if the selected region or tenant cannot provide it. The server uses one endpoint and cannot follow cluster redirects.

## Provision

Use matching tenant and subscription credentials for AzureRM and AzAPI through federated runner authentication. Set `ARM_SUBSCRIPTION_ID` explicitly. The provisioner needs role assignment and private networking rights. Give the operations group its Entra object ID. Use a separate private vault for administrative credentials. Supply `TF_VAR_dba_password` ephemerally at plan and apply and increment `dba_revision` for rotations. Do not use a password argument or tfvars entry.

Add the following to [the site inputs](../README.md#provisioning-boundary), substituting a supported patch and real group. Check global name availability and Key Vault recovery reservations first.

```hcl
prefix             = "dm-unique03"
region             = "eastus2"
admin_group        = "00000000-0000-0000-0000-000000000000"
kubernetes_version = "1.35.5"
dba_revision       = 1
```

The module attaches the egress IP and NAT before AKS uses `userAssignedNATGateway`. Keep the inbound Standard LB address separate. Allow Cilium overlay DNS, private API, admission callbacks, workload token exchange and HTTPS to Entra, model endpoints and trusted JWKS. Connect a private runner via its own routed subnet. Resolve the AKS private zone and link or forward the data-service zones to that runner. Obtain user credentials with Azure CLI and kubelogin as the authorized group. Local accounts are disabled. Wait for identity and RBAC propagation before bootstrap.

## Node identity isolation

Set `CLOUD=aks` for the shared controller stage. Apply [the egress policy](application-egress.yaml) before starting any server, including after cluster recreation. The policy excludes [Azure IMDS](https://learn.microsoft.com/azure/aks/imds-restriction) for Dense-Mem pods. A separate pod selector path preserves cluster DNS and other pod destinations under [Azure CNI powered by Cilium](https://learn.microsoft.com/azure/aks/azure-cni-powered-by-cilium). The External Secrets controller in `external-secrets` uses federated authentication and is outside the application selector.

Keep host networking disabled. Check that no additive policy grants metadata access. From an isolated non-host-network pod with the application labels, require direct TCP access to `169.254.169.254:80` to fail without requesting a token. Check DNS, private data endpoints and model HTTPS still work. Stop if metadata is reachable or enforcement is uncertain. Repeat after network or cluster upgrades.

## Data and identity

Use `operations.primary` for Flexible Server with `sslmode=verify-full`. Supply the current Azure PostgreSQL root bundle in `$PRIVATE/postgres-ca.pem` and check the `VECTOR,PGCRYPTO` allowlist before [database bootstrap](../README.md#database-bootstrap). Allow storage for WAL, index builds, upgrades and a second recovery target. Snapshot and PITR charges persist outside application lifetime.

Resolve the **normal** Managed Redis hostname in `operations.redis` through `privatelink.redis.azure.net` and the approved `redisEnterprise` connection. Ensure it returns a private IP and public access is off. Connect with TLS on 10000, DB 0. Transfer the current access key directly to the runtime vault's `redis-password` via a private operator SDK process without logging it, printing it, or passing it through OpenTofu. Store the remaining named runtime strings there using a separate publisher. For rotation, validate the alternate key, switch the vault entry, wait for sync, renew pods and confirm new connections before regenerating the old key.

The service account `dense/runtime-reader` uses federated identity with Key Vault Secrets User on **only** the runtime vault. Keep the DBA and provisioning credentials elsewhere. Require denial of access from the app identity and unrelated accounts. Verify the vault hostname resolves through `privatelink.vaultcore.azure.net`. Use [the shared controller and certificate stages](../README.md#private-controller-stage).

## Entra before opening ingress

1. Register a single-tenant API and authorized clients. Configure access token version 2, delegated API scopes, consent and exact callback URIs. Register a separate web callback at `https://<domain>/ui/api/sso/callback` if portal SSO is enabled.
2. Via private Control, set `PUBLIC_BASE_URL` to the HTTPS origin. Select the external authority for MCP with `https://login.microsoftonline.com/<tenant-guid>/v2.0` as issuer, its trusted discovery JWKS URL and the API application GUID as audience. Match signed access token `iss`, `aud`, `sub`, tenant and expiry. Map `oid` to the entitled identity and `scp` to permitted scopes. Verify active team membership and entitlement expiry. Keep refresh tokens at the client.
3. Reject ID tokens, opaque tokens, an incorrect audience or tenant, unknown subjects, missing scopes, expired entitlements and disabled memberships. Do not enable a second issuer or route SCIM through the user gateway. Use an approved dedicated private provisioning path if required.

## Recovery

Restore PITR to another private Flexible Server with linked DNS, the same extension allowlist, verified roots, HA and equivalent grants. Confirm new endpoints from the runner and workloads, verify isolated data and follow [the offline procedure](../../charts/dense-mem/README.md#offline-changes-and-recovery). Preserve failover placement. Before separately authorized cleanup verify subscription, exact resource group and generated node group, private endpoints, DNS links, locks, LB, NAT and backups. Do not purge a soft-deleted vault. Account for retention and name reuse restrictions.
