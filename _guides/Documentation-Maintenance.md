---
title: "Documentation Maintenance"
permalink: "/Documentation-Maintenance/"
legacy_source: "Documentation-Maintenance.md"
workflows: ["docs"]
---

# Documentation Maintenance

This site holds the approved target architecture and recommended workflows. Describe behavior, boundaries, and outcomes directly. Keep design rationale and decision history in ADRs and issues. Label approved behavior that awaits implementation and verify deployment availability separately.

The general documentation review covered the guides, lessons, walkthroughs, and source links for contract `dense-mem.v2.8.0` after the memory-pack removal. The table records later source revisions and their release status. [General review revision](https://github.com/markhuangai/dense-mem/commit/4376b27fa6c2d650645df0caff3fe1b63d7c02b6)

## Deployment reference status

[Cloud Deployment References]({{ '/Cloud-Deployment-References/' | relative_url }}) tracks the Helm and managed-cluster source candidates. After the application change reaches main, link the chart and cloud directory guides from that page before merging the site change. Verify the published revision separately. Keep live and performance evidence outstanding until sanitized receipts cover the required commits.

## Implementation Status

| Subject | Source behavior | Availability boundary |
| --- | --- | --- |
| Remember and tool progress | Synchronous terminal outcomes. Every tool can send optional bounded progress notifications. | Implemented in the reviewed source; [client presentation]({{ '/MCP-Clients/#remember-progress' | relative_url }}) depends on the host. |
| V3 PostgreSQL installer | [Upgrade boundary and recovery]({{ '/Operations-Runbook/#v3-database-entry' | relative_url }}) for fresh databases and the final v2.9.9 checkpoint. | Entry and control retirement merged in [#1178](https://github.com/markhuangai/dense-mem/pull/1178). The integrity migration `20261228010000` is on `main`. Verify the deployed image by digest. Direct promotion to v3.0.0 retains RC build metadata. |
| Independent teams | [Existing teams and interrupted imports]({{ '/Operations-Runbook/#transfer-a-team-between-installations' | relative_url }}) after online team transfer retirement. Erasure applies locally. | [PR #1240](https://github.com/markhuangai/dense-mem/pull/1240) merged into `main`. Verify that the target image includes migration `20261231135819`. |
| Evidence-only cutover | Migration `20261110010000` resets derived organization and retains Evidence for subsequent maintenance. | Performed by released v2.8.0. The v3 installer verifies it on upgrades from v2.9.9. Fresh v3 installations have no v2 history. For details, see [cutover and rebuild]({{ '/Operations-Runbook/#evidence-only-cutover' | relative_url }}). |
| Staging deployment | The selected image performs migrations before read-only verification and startup. | Requires the manually installed host helper; live installation and deployment were not inspected in this audit. |
| PostgreSQL load reduction | Statement-scoped space policies, single search-document writes, per-space erasure hold checks with lease renewal, ordered Topic maintenance locks, slow-query summaries, batched operation-log writes, Compose server tuning, and the load diagnostics in [Telemetry]({{ '/Telemetry/#postgresql-load-diagnostics' | relative_url }}). | Introduced by [application change #882](https://github.com/markhuangai/dense-mem/pull/882), merged at revision `f786f02390fb3c04bbb720187ac4c295932c65ee` and released in v2.9.2. Migrations `20261129020000` to `20261129020003` need an offline upgrade; see the [Operations Runbook]({{ '/Operations-Runbook/#postgresql-statement-statistics' | relative_url }}). Check the deployed image revision. |
| Dense-Mem as sole MCP issuer | [Reconnect procedure]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }}) | [#1194](https://github.com/markhuangai/dense-mem/issues/1194) requires an image containing `20261229031632`. The linked procedure assumes the target image also includes `20261231135819`. Use the release guide for earlier images. The pinned v2.9.9 deployment predates both changes. |
| Built-in MCP OAuth | Built-in authorization server, named `/mcp/c/<name>` connections, Connected apps, control OAuth status and connections, and OAuth diagnostics. | Introduced by [application change #875](https://github.com/markhuangai/dense-mem/pull/875), merged at revision `1e626fb8ca0be3eb15f4a3fd032e98816b84d5c2` and released in v2.9.2. Check the deployed image revision. The v2.9.3 source includes the follow-up base-path, request-validation and grant-lifecycle fixes. [Merged follow-up](https://github.com/markhuangai/dense-mem/commit/cd3a0129f3c6b200f2405d017fdbb98814e29a56) |
| Shared public URL and MCP team selection | One `PUBLIC_BASE_URL` supplies MCP discovery and the employee callback. Clients connect to `<base>/mcp` and each built-in grant authorizes one team. [OAuth architecture](https://github.com/markhuangai/dense-mem/blob/main/adr/architecture.md#oauth) | The cutover requires an image containing migration `20261211010000`. Confirm the deployed image revision before replacing an existing connection. [Upgrade procedure]({{ '/Configuration/#base-path-upgrade-check' | relative_url }}) |
| Memory pack removal | `tools/list` no longer lists `export_memory_pack`. The `dense-mem.memory-pack.v3.0` artifact is removed; calling the tool returns JSON-RPC `-32601`. `trace_memory` reads provenance for one Evidence ID per call. The MCP prompt `export_memory_as_agent_skill` is removed with it, and the server no longer advertises the `prompts` capability. | Removed by [application change #891](https://github.com/markhuangai/dense-mem/pull/891), merged at revision `4376b27fa6c2d650645df0caff3fe1b63d7c02b6`; not in a release at this review. Released v2.9.2 still exposes the tool. Check the deployed image revision and authenticated `tools/list`. |
| Current Evidence browsing | `list_evidence` pages through one authenticated private or shared collection with bounded exact previews. [Usage and continuation]({{ '/Using-Dense-Mem/#browse-a-collection' | relative_url }}). | Implemented in [the MCP inventory contract](https://github.com/markhuangai/dense-mem/blob/main/internal/recall/README.md#mcp-inventory-contract), retaining contract `dense-mem.v2.8.0`. Released v2.9.2 does not include `list_evidence`; an image supports it only when its build includes this implementation. Check the deployed image revision and authenticated `tools/list`. |
| Portal and Grafana audit | Complete team, credential, and IP-ban lists; lighter portal polling; cached, compressed portal assets and unframeable portal pages; embedding error panels that count every code; and the Topic maintenance batch and lock-wait metrics in [Telemetry]({{ '/Telemetry/#active-metrics' | relative_url }}). | Proposed in the pending [application change #894](https://github.com/markhuangai/dense-mem/pull/894) at revision `1ad5474c2c8b8d023c3d9377e1fe39be8b4b6045`. Not available in an image until that change merges and a release includes it. Check the deployed image revision. |

Source implementation does not establish the state of a deployed image or database. [The MCP contract](https://github.com/markhuangai/dense-mem/blob/main/adr/architecture.md#mcp-contract) governs terminal MCP outcomes; [the Evidence model](https://github.com/markhuangai/dense-mem/blob/main/adr/domain-model.md#evidence-and-occurrences) defines the Evidence-only boundary. Detailed verification receipts remain with the linked changes: [Remember progress](https://github.com/markhuangai/dense-mem/pull/745), [organization reset](https://github.com/markhuangai/dense-mem/pull/757), and [staging deployment](https://github.com/markhuangai/dense-mem/pull/753).

## Repository Documentation And Publication

| Location | Responsibility |
| --- | --- |
| Root READMEs on main | Short overview, working quickstart and navigation. |
| Directory READMEs on main | File-specific instructions for examples, scripts, packages, and test fixtures. |
| `docs-source` branch | Canonical source for guides, interactive steps, and examples. |
| markhuang.ai | Published documentation compiled from the structured source. |

Follow the [repository documentation delivery policy](https://github.com/markhuangai/dense-mem/blob/main/.github/workflows/README.md#publish-documentation) for companion PRs and separate worktrees.

### Publish And Recover

```mermaid
flowchart LR
  Change[Guide change] --> Check[Check source and contracts]
  Check --> Merge[Merge to docs-source]
  Merge --> Sync[Content sync pulls the merged commit]
  Sync --> Verify[Verify the public routes]
```

After a site PR merges, wait for the 30-minute `content.markhuang.ai` sync or dispatch it when authorized. Compare `commitSha` in `https://cdn.markhuang.ai/docs/dense-mem/sync-state.json` with the merged commit, then open the affected routes and step or heading links at `https://markhuang.ai/docs/dense-mem`.

If the sync fails, inspect the run and source commit. Make the fix through a documentation PR, then verify the resulting sync. The PR check verifies the candidate source; the sync receipt and public routes establish publication.

## Canonical Page Ownership

| Subject | Owner |
| --- | --- |
| Reader orientation and navigation | [Story]({{ '/' | relative_url }}), [system index]({{ '/system/' | relative_url }}), and [reference guides]({{ '/guides/' | relative_url }}). |
| Components, dependency direction, runtime composition | [Architecture]({{ '/Architecture/' | relative_url }}). |
| Exact Evidence, occurrence/revision meaning, ownership, lifecycle, temporal semantics | [Evidence Model And Lifecycle]({{ '/Evidence-Model-And-Lifecycle/' | relative_url }}). |
| Topics, direct membership, equivalence, freshness, maintenance and manager publication | [Topics And Organization]({{ '/Topics-And-Organization/' | relative_url }}). |
| Staging, duplicate/assessment orchestration, stage progression, deadlines, embeddings, atomicity and replay | [Memory Write Pipeline]({{ '/Write-Pipeline/' | relative_url }}). |
| Storage families, durable versus rebuildable state | [Data Model And Storage]({{ '/Data-Model-And-Storage/' | relative_url }}). |
| Tenant keys, constraints, transactions, RLS, generation and topology mechanics | [PostgreSQL Cluster-Safe Schema]({{ '/PostgreSQL-Cluster-Safe-Schema/' | relative_url }}). |
| Recall eligibility, branches, grouping, topic follow-up and degradation | [Recall Ranking]({{ '/Recall-Ranking/' | relative_url }}). |
| Similarity, candidate fusion and typed relevance reranking | [Vector Search And Ranking]({{ '/Vector-Search-And-Ranking/' | relative_url }}). |
| Physical vector execution, dimensions, HNSW/halfvec and index lifecycle | [ANN, HNSW, And Halfvec]({{ '/ANN-HNSW-And-Halfvec/' | relative_url }}). |
| Public tools, complete protocol/progress examples, field bounds, result/error shapes | [Technical Reference]({{ '/Technical-Reference/' | relative_url }}). |
| Recommended host workflow | [Using Dense-Mem]({{ '/Using-Dense-Mem/' | relative_url }}). |
| Installation and host connection | [Quick Start]({{ '/Quick-Start/' | relative_url }}), [MCP Clients]({{ '/MCP-Clients/' | relative_url }}), each for its own procedure. |
| Python, ADK and LangChain adapter use | [Framework Integrations]({{ '/Framework-Integrations/' | relative_url }}). |
| Authentication, principal, authorization, spaces and exposure policy | [Request Lifecycle And Security]({{ '/Request-Lifecycle-And-Security/' | relative_url }}). |
| Credential administration and owner erasure requests | [Portals And API Keys]({{ '/Portals-And-API-Keys/' | relative_url }}). |
| IdP setup, entitlement mapping and directory provisioning | [User Portal SSO]({{ '/User-Portal-SSO/' | relative_url }}). |
| Evidence replacement/retraction and conflict inspection/decisions | [Conflicts And Corrections]({{ '/Conflicts-And-Corrections/' | relative_url }}). |
| Recall feedback retirement | [Recall Feedback]({{ '/Recall-Feedback/' | relative_url }}). |
| Setting names, defaults and configuration source | [Configuration]({{ '/Configuration/' | relative_url }}). |
| Ingress and distributed-coordination deployment | [Public HTTPS And Redis]({{ '/Public-HTTPS-And-Redis/' | relative_url }}). |
| Startup, incidents, maintenance, backup and recovery procedures | [Operations Runbook]({{ '/Operations-Runbook/' | relative_url }}). |
| Metrics, operational diagnostics, cost and export interpretation | [Telemetry]({{ '/Telemetry/' | relative_url }}). |
| Source-change workflow, test layers and release checks | [Development And Testing]({{ '/Development-And-Testing/' | relative_url }}). |
| Evaluation protocol, identity, manual runs and artifacts | [Evaluation]({{ '/Evaluation/' | relative_url }}). |

## Single-Source Rules

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Claim["Changed rule"] --> Owner["Edit the owner"]
  Owner --> Links["Link from other pages"]
  Links --> Examples["Check examples + diagrams"]
  Examples --> Validate["Verify source"]
  Validate --> Status["Record implementation gaps"]
  Status --> Publish["Publish target + status"]
```

Keep complete schemas/examples in Technical Reference, defaults in Configuration, policy in its owning page, and procedures in their workflow/runbook. Framework-native snippets may illustrate their integration without restating the wire schema. Short reader summaries are useful; copied decision tables and full diagrams create competing authority.

Prefer an illustrative diagram for relationships, ordering, boundaries, and failure paths. Use a small table for fields or outcomes. Keep prose for constraints, exceptions, and details the visual cannot express. Preserve distinct subjects rather than merging unrelated responsibilities to reduce page count.

Retired feature URLs retain only short pointers and are absent from active navigation. Delete redundant pages after moving any unique current material. Remove completed plans and obsolete release narratives; preserve exact identifiers still emitted by code, such as artifact formats and `retired_contract`.

## Updating And Verifying

1. Record the approved target, inspected source revision/worktree state, and implementation gaps; read relevant accepted ADRs, callers, owners, and tests.
2. Update the canonical explanation and all affected links, examples, and diagrams together.
3. Test a concrete adverse reading: private-bound access, stale topic/revision, malformed provider response, required failure, or unknown delivery.
4. Validate links/anchors, examples, source identifiers, diagrams, and the final diff.
5. Publish only through the authorized repository workflow and verify its resulting revision.

| Material | Verification |
| --- | --- |
| Complete tool JSON | Current registry schemas and semantic input validation; also validate complete protocol envelopes and any explicitly labeled target examples. Substitute only explicit returned-ID/new-key placeholders. |
| Python snippets | Parse/compile and check current client types, methods, options, and constructor signatures. |
| Shell/config snippets | Syntax plus existing scripts, routes, parser settings, and deployment examples. |
| Source/lifecycle claims | Domain policy, adapters, migrations, real PostgreSQL tests and supported consumers. |
| Site links | Resolve generated pages and heading or step anchors, including changed inbound links. |
| Mermaid | Extract backtick and tilde fences; parse with pinned temporary tooling and render/inspect substantial diagrams. |

Flowcharts use `%%{init: {"flowchart": {"curve": "linear"}}}%%`; sequence diagrams use `%%{init: {"sequence": {"rightAngles": true}}}%%`.

```bash
git diff --check
git diff --stat
git status --short
```

Inspect retired-term matches in context. Microsoft Graph, dependency graphs, and HNSW indexes are not retired factual memory features. Do not erase current historical-read/error identifiers with a blanket text replacement.

Report the source baseline, changed responsibilities, executed validation, publication commit, and remaining uncertainty. Preserve concurrent worktree edits and distinguish static inspection from live service proof.
