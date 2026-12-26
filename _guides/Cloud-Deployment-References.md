---
title: "Cloud Deployment References"
permalink: "/Cloud-Deployment-References/"
workflows: ["deploy","storage","diagnose"]
---

# Cloud Deployment References

These are customer-operated **reference designs** for Kubernetes. The chart and modules are source candidates. Installation, recovery, performance and security drills are outstanding. A published guide or a successful infrastructure plan cannot establish production suitability.

## Choose the environment

Use the same digest of the production server everywhere. Start with one writer, one writable PostgreSQL 18 primary and authenticated Redis. PostgreSQL owns Evidence and audit history. Redis coordinates replicas. Loss of Redis must stop distributed work that needs it. Never switch isolated replicas to local coordination during an outage.

| Platform | Private data plane | Who can read runtime secrets | Budget and check before provisioning |
| --- | --- | --- | --- |
| GKE Standard | Regional Cloud SQL and Standard HA Memorystore over private services access | A Kubernetes service account with Secret Manager access on named secrets | Regional node count is per zone. Reserve pod and service ranges and space for both managed services and a parallel restore. Check regional CPU, external IP and peering quotas. |
| EKS | Multi-AZ RDS and a single ElastiCache replication group with automatic failover | A dedicated IAM role bound to the exact service account and audience | Allow for managed nodes, cross-zone traffic, NAT gateways, public NLBs, KMS requests, subnet addresses and ENIs during node replacement. |
| AKS | Zone-redundant Flexible Server and Azure Managed Redis with Private Link | A federated identity with Key Vault Secrets User on a runtime-only vault | Check zone capacity, PostgreSQL 18, Managed Redis B5 and preview NoCluster support, public IP and private endpoint quotas before committing spend. |

Estimate monthly cost in the region's calculator before applying. Include 730 hours each of cluster fees, nodes, HA database and cache, load balancing and NAT. Add backup growth beyond allowance, restore headroom, outbound bytes, protected log retention, model calls, DNS and secret access. A stopped application leaves managed services billable. Set alerts and an owner for each disposable account.

## Install in stages

1. Pin a reviewed source commit, chart package version and image digest separately. Record provider locks, cluster and add-on versions, region, addresses, replica and connection limits, retention, host, issuer and monitoring choices. Use an isolated account, project or resource group. Keep plans and encrypted, locked state private. Use short-lived operator access from a runner with private routing and DNS.
2. Establish the private cluster and data services. Allow DNS, the private API, admission webhooks, registry pulls and outbound TLS to the chosen model, identity and secret services. Verify that a different workload cannot read these secrets. Keep DBA credentials outside the runtime store. Enable `vector` and `pgcrypto` as DBA. Give the dedicated non-owner login migration rights in its own database with no privileged memberships or RLS bypass. Reserve at least `(replicas + 1) × (max_open + 2)` connections plus operator and managed-service reserves.
3. Install the pinned controllers and network policies from the chosen directory guide. Point public DNS at the L4 load balancer. Check all A and AAAA records from outside and inside. Use local traffic policy and preserve client addresses. Keep gateway request logs off. Discard untrusted forwarding headers and allow streaming without buffering. Confirm that the certificate is Ready and its chain and hostname match before creating public routes.
4. Sync named runtime secrets, install one replica with public routing off and wait for migration and readiness. Use an authorized loopback port-forward to private Control on 8090. Configure `PUBLIC_BASE_URL` as the HTTPS origin without a path, provision the team and active membership, and choose the external issuer before granting access. Scale with Redis, then enable the TLS routes. Follow [MCP Clients]({{ '/MCP-Clients/' | relative_url }}) for onboarding.
5. Record the actual revision and observations privately. Do not publish a kubeconfig, client bearer token, provider payload, plan, state or unredacted diagnostics.

Only a temporary cert-manager HTTP-01 solver answers challenge requests on port 80. No redirect or application route belongs there. On 443 admit only MCP, the user portal, OAuth and its discovery endpoints. Deny public Control, metrics, health, readiness, SCIM and transfer paths. Port 8090 is shared by Control and authenticated metrics. A permitted monitoring pod can reach the listener and must still be denied administrative access. Restrict both pod labels and namespace administration.

## Identity and trust

Use the [external protected resource settings]({{ '/Configuration/#mcp-oauth-authority' | relative_url }}). Require signed access tokens with the exact issuer, API audience, subject, expiry, trusted JWKS and mapped scopes. Reject opaque tokens, Google ID tokens, expired entitlements and inactive or unmapped members. For GKE, keep ADK session ownership bound to the original authenticated principal. See [Framework Integrations]({{ '/Framework-Integrations/' | relative_url }}).

For Entra, register the API and clients in the intended tenant before installation. Request v2 access tokens for the API. Match the tenant v2 issuer, API application GUID audience, JWKS and delegated `scp` values. Map the tenant identity and `oid` to the active member, validate `sub` and enforce entitlement expiry. Register the portal callback separately if using SSO. Dense-Mem acts as the protected resource. Keep refresh tokens with the client. Use a separate approved private provisioning path for directory changes.

## Replace a pod

For **unchanged** Redis-backed replicas, pause concurrent maintenance. Before withdrawing one pod, confirm another healthy pod serves both Services and the gateway, enough capacity remains for the load, and the current disruption budget permits an eviction. A routing label change bypasses the budget. Stop if any condition fails.

Withdraw the selected pod using the routing label in the chart guide. Confirm both EndpointSlices and all gateway backends have dropped its address. Monitor remaining capacity while draining connections and operations, including the 180-second Remember budget. Check active streams and request outcomes. Recheck disruption capacity before using the Eviction API.

If capacity disappears, the drain is uncertain or eviction is blocked, immediately restore routing to the original pod while it is still healthy and nonterminating. Confirm recovery at both Services and the gateway. Escalate if recovery fails. After an accepted eviction, wait for the old UID to disappear and the replacement to be Ready and serving before continuing. The 10-second preStop and 75-second termination grace begin after draining.

A disconnected stream does not establish the outcome. Retry an unknown Remember result with the **same request and idempotency key**. Confirm one durable publication and Trace its provenance. A single replica has downtime. For local coordination, suspend reconciliation, scale to zero and confirm the old process has stopped before starting its successor. Fence an unreachable node first.

## Change configuration or version

Close traffic and drain before changing the pod template, including configuration. Expect downtime with Recreate. Avoid rollout restart and automatic rollback. For a version change follow the [offline upgrade contract](https://github.com/markhuangai/dense-mem/blob/main/adr/architecture.md#offline-upgrades).

1. Suspend reconciliation and stop all application writers, maintenance jobs and other users of the migration login. Scale every installation to zero. Prove quiescence using database sessions and service inventories. For databases older than v2.8.0, complete the released v2.8.0 transition first. Before starting a v3 image, follow the [offline upgrade procedure]({{ '/Operations-Runbook/' | relative_url }}) to reach and verify the v2.9.9 checkpoint.
2. Capture a consistent backup, restore in isolation and verify extension versions, schema, counts, Evidence, receipts and access boundaries. Record the recovery point, elapsed time and storage headroom. Keep the primary closed.
3. Install one target pod. Watch the migration lock, checkpoints, phase counts and readiness in [Operations Runbook]({{ '/Operations-Runbook/' | relative_url }}). On timeout, inspect the blocker, remaining disk, WAL and lock ownership. Keep all writers offline, correct the cause and resume the same migration. Never run a second migrator concurrently.
4. Reconcile the data before scaling and reopening. Before new writes, use a compatible previous image only if its migration history matches, or restore the verified backup and matching binary. After writes resume, repair forward. Never run a down migration or silently discard accepted writes.

## Restore and incidents

Restore Cloud SQL backups or point-in-time recovery to an isolated instance, RDS snapshots or PITR to a separate instance, and Flexible Server recovery to a new private server. Restrict restored data as strictly as production. Verify private DNS, routes, firewall rules, new host, login grants and TLS trust before connecting. Cloud SQL may issue a different dedicated CA. Reissue the DSN and mount its matching trust bundle. Verify the correct primary and absence of old writers before switching. Preserve the original target for investigation.

For Redis failover, inspect TLS, primary resolution, authentication and coordination errors. Do not promote Redis data to durable history. For certificate renewal failures, inspect Certificate, Order, Challenge and solver events, gateway selection and DNS loopback before changing the issuer. Keep port 80 challenge-only. Introduce overlapping roots before CA replacement, renew pods, confirm fresh connections, then retire old roots. Follow the cloud guide in the checkout for provider-specific credential rotation.

Keep protected console logs from **every affected pod** before replacement. Restrict access, encrypt storage, define retention and deletion deadlines and audit retrieval. INFO cannot reconstruct prior DEBUG exchanges. Use an isolated reproduction with DEBUG enabled beforehand. Keep raw captures out of support tickets. Follow the [deployment drills]({{ '/Development-And-Testing/#deployment-reference-drills' | relative_url }}) for evidence and failure handling.

## Retirement

Close traffic, stop writers and verify the retained backup. Inventory cluster-created load balancers, DNS, NAT, storage, private endpoints, external Redis, keys and protected state. Compare tenant, account, region, immutable IDs and prefix against the original inventory. Stop on shared or ambiguous ownership. Obtain explicit approval for that exact inventory before lifting any deletion safeguard. Remove application routes and controllers in dependency order while the cluster still exists. Confirm final snapshots and retention obligations, then reconcile the remaining inventory and billing. Keep audit evidence outside the retiring project.
