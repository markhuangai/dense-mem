# Architecture decisions

| Start here | Question |
| --- | --- |
| [Business purpose](business-purpose.md) | What should a future client learn from earlier conversations? |
| [Domain model](domain-model.md) | What is Evidence, who controls it and what can change? See [private and shared authority](domain-model.md#destinations-and-ownership), [membership changes](domain-model.md#leaving-and-rejoining-a-team) and [local team deletion](domain-model.md#local-team-deletion) for the ownership boundary. |
| [Architecture](architecture.md) | How do requests, providers, authorization and storage work together? See [independent installations](architecture.md#independent-installations), [audit retention](architecture.md#audit-retention) and [offline upgrades](architecture.md#offline-upgrades) for the v2.9.9 checkpoint, immutable SQL archive and v3 integrity migration. |
| [Coding principles](coding-principles.md) | Where does a rule belong and how much code does it need? |
| [Testing principles](testing-principles.md) | What proves a change works and fails safely? |

The five records above describe the accepted decisions. See the
[repository guidance](../AGENTS.md#architecture-decision-records) for how to
review and update them.

## Numbered records in Git history

The first column links to the original texts or their directory in Git history,
including the full versions of 0003–0006. The two records numbered 0017 have
different filenames. The second column points to the current rule or records
its retirement.

| Historical record | Current decision or disposition |
| --- | --- |
| [0001 · MCP tools](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0001-predictable-mcp-tool-contracts.md) | [MCP contract](architecture.md#mcp-contract) and [replay](architecture.md#intake-and-publication). Polling retired. |
| [0002 · Public behavior](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0002-public-behavior-e2e-assurance.md) | [Positive and adverse cases](testing-principles.md#positive-and-adverse-cases) |
| [0003 · Single owner](https://github.com/markhuangai/dense-mem/blob/1acceebb03c45a54b20d522347f3b94630aa892f/adr/0003-single-owner-authoritative-logic.md) | [One owner for each decision](coding-principles.md#one-owner-for-each-decision) |
| [0004 · KISS](https://github.com/markhuangai/dense-mem/blob/1acceebb03c45a54b20d522347f3b94630aa892f/adr/0004-prefer-simplest-sufficient-design.md) | [Simplest sufficient design](coding-principles.md#simplest-sufficient-design) |
| [0005 · Capability boundaries](https://github.com/markhuangai/dense-mem/blob/1acceebb03c45a54b20d522347f3b94630aa892f/adr/0005-capability-module-boundaries.md) | [Capability boundaries](architecture.md#capability-boundaries). Manifests retired. |
| [0006 · Architecture enforcement](https://github.com/markhuangai/dense-mem/blob/1acceebb03c45a54b20d522347f3b94630aa892f/adr/0006-permanent-architecture-enforcement.md) | [Design review](coding-principles.md#failures-and-review). Inventory checker retired. |
| [0007 · Relationship proposals](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0007-client-proposed-relationship-intake.md) | Retired with the [factual graph](domain-model.md#evidence-and-occurrences). |
| [0008 · Foundation](https://github.com/markhuangai/dense-mem/tree/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr) | Retired. See [Evidence equivalence](domain-model.md#evidence-equivalence). |
| [0009 · Private sessions](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0009-private-session-ingestion.md) | [Session staging and recovery](architecture.md#intake-and-publication) |
| [0010 · Legacy retirement](https://github.com/markhuangai/dense-mem/tree/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr) | Dream retired. See [retained history](domain-model.md#lifecycle-and-privacy). |
| [0011 · Memory destinations](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0011-explicit-memory-destinations.md) | [Ownership](domain-model.md#destinations-and-ownership), [erasure](domain-model.md#lifecycle-and-privacy) and [upgrades](architecture.md#offline-upgrades) |
| [0012 · Maintenance allowances](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0012-operator-maintenance-allowance.md) | Retired. See [maintenance](architecture.md#maintenance). |
| [0013 · Parallel maintenance](https://github.com/markhuangai/dense-mem/tree/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr) | [Admission and concurrency](architecture.md#maintenance) and [group publication](architecture.md#evidence-equivalence) |
| [0014 · Context limits](https://github.com/markhuangai/dense-mem/tree/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr) | [Provider limits](architecture.md#provider-limits) and [usage accounting](architecture.md#maintenance) |
| [0015 · Typed Decisions](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0015-optional-typed-decisions.md) | [Decision providers](architecture.md#decision-providers) and [diagnostics](architecture.md#operator-diagnostics) |
| [0016 · Semantic parent links](https://github.com/markhuangai/dense-mem/tree/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr) | Retired. |
| [0017 · Automatic refinement](https://github.com/markhuangai/dense-mem/tree/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr) | Retired with its graph sources. |
| [0017-evidence-only-memory-without-factual-relationships.md](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0017-evidence-only-memory-without-factual-relationships.md) | [Purpose](business-purpose.md), [Evidence](domain-model.md#evidence-and-occurrences) and [lifecycle](domain-model.md#lifecycle-and-privacy) |
| [0018 · Payloads and migrations](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0018-feature-owned-payloads-and-resumable-migrations.md) | [Storage](architecture.md#storage-and-retrieval) and [resumable upgrades](architecture.md#offline-upgrades) |
| [0019 · Design review](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0019-code-ownership-and-design-review.md) | [Coding principles](coding-principles.md) and [capability boundaries](architecture.md#capability-boundaries) |
| [0020 · Incremental assignment](https://github.com/markhuangai/dense-mem/tree/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr) | Retired. |
| [0021 · Relational storage and offline upgrades](https://github.com/markhuangai/dense-mem/tree/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr) | [Offline upgrades](architecture.md#offline-upgrades) remain in force. |
| [0022 · Decision budgets](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0022-authoritative-decision-api-and-runtime-token-budgets.md) | [Routing thresholds](architecture.md#decision-providers) and [request limits](architecture.md#provider-limits) |
| [0023 · Assignment and consolidation](https://github.com/markhuangai/dense-mem/tree/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr) | Retired. See [Evidence equivalence](architecture.md#evidence-equivalence). |
| [0024 · MCP OAuth](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0024-builtin-mcp-oauth-authorization-server.md) | [Dense-Mem issuance and employee consent](architecture.md#oauth) and [private spaces](domain-model.md#destinations-and-ownership) |
| [0025 · Memory pack retirement](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0025-retire-memory-pack-export.md) | Packs and export prompts retired. See [Evidence reads](architecture.md#reading-evidence). |
| [0026 · PostgreSQL access paths](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0026-postgresql-18-access-paths-under-rls.md) | [Retrieval under row-level security](architecture.md#storage-and-retrieval) |
| [0027 · Evidence inventory](https://github.com/markhuangai/dense-mem/blob/9dacdb701cf8dae8a222fb960c167d385a114a4b/adr/0027-bounded-current-evidence-inventory.md) | [Browsing current Evidence](architecture.md#reading-evidence) |
