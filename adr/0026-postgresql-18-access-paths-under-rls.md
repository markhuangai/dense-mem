# ADR 0026: PostgreSQL 18 access paths for Topics and Recall under row-level security

- Status: Accepted
- Date: 2026-12-03
- Issue: [#863](https://github.com/markhuangai/dense-mem/issues/863)

## Context

Dense-Mem scopes candidates to the authenticated team, allowed spaces and current generation before they leave PostgreSQL. Candidate hydration checks eligibility again. The PostgreSQL load reduction in [#882](https://github.com/markhuangai/dense-mem/pull/882) moved space lookups out of per-row policy helpers. The notes from [#859](https://github.com/markhuangai/dense-mem/issues/859) distinguish partial-index predicate matching, planner costing and the row-security barrier for non-leakproof operators.

## Decision

Retain the current scoped query paths for these four relations. Compare new access paths in a separate change with authorized hydration, rank and placement evidence under the application role.

| Relation | Supported path | Rationale |
| --- | --- | --- |
| `topic_embeddings` | Keep the production nearest-candidate query, exact reranking and current Topic hydration. | The production SQL and the sort-only control scanned and sorted. The strict dimension predicate exposed the HNSW path when sorting was discouraged, while default costs still favored a scan. |
| `topics` | Keep scoped full-text ranking with freshness checks. | The application role applied full-text matching as a filter. The admin control could use `topics_fts_idx`. The rarity of a hit did not lift the security barrier. |
| `topic_record_heads` | Keep the scoped name match and revision lookup. | An exact normalized names projection would require an offline schema change, a resumable backfill and reconciliation under [ADR 0021](0021-relational-topics-and-offline-upgrades.md). A covering btree carrying all names can exceed its index-entry limit. |
| `search_documents` | Keep lexical, exact and ANN Recall paths with authorized hydration. | Application lexical queries used scoped scans. The default ANN query also scanned and sorted with the application role, while the admin control used HNSW. Sorting costs distinguished the measured Recall ANN behavior from the Topic predicate issue. |

The application role retains row-level security. PostgreSQL marks `ts_match_vq` and `arrayoverlap` as non-leakproof. Preserve the authorization boundary and PostgreSQL's operator classifications.

## Verification

The disposable fixture uses PostgreSQL 18 and pgvector 0.8.2, an 8:1 distribution of 256 and 2,048 active records, 1,024-dimensional vectors, and rare and common matches. It also seeds rows for a foreign team, an earlier generation and a private owner. Tests capture production statements with their bound values and run `EXPLAIN (ANALYZE, VERBOSE, BUFFERS, FORMAT JSON)` under both roles and both prepared-plan modes. The first explained names lookup follows seeding and query capture. The next three yield the warm median and per-sample buffers.

Collect a representative production measurement before deciding whether the exact names projection is warranted. The hosted measurements have no latency cutoff.

### Topic measurements

The [Topic job](https://github.com/markhuangai/dense-mem/actions/runs/47016611564/job/143948432366) used source `acee5a2648257e879a07634ebe4b3154e11ba170` and PostgreSQL 18.4. The application role's default Topic vector plan over the larger scope read 2,048 embedding rows against estimates of 16 (custom) and 3 (generic). It took 16.21 and 16.22 ms respectively. With only the strict predicate, both estimates dropped to one and the plans still scanned. Disabling sort on the original statement also left the scan. Combining the strict predicate and sort control selected HNSW in both roles and modes. In the larger application scope it read 100 index candidates and used 1,948 shared buffer hits, versus 13,347 (custom) or 13,387 (generic) for the production statement. The ordinary Topic ANN and exact paths returned the same 20 IDs in the same order on this fixture.

On the larger scope, rare lexical search produced one eligible Topic and common search produced 256 matches before ranking and limiting. The application role scanned 2,048 scoped rows under both modes. The admin custom plan used `topics_fts_idx` for the rare and common probes, with 3 and 289 index matches across the fixture before scope filtering. The `topics`, `topic_embeddings` and `topic_record_heads` heaps occupied 704,512, 344,064 and 368,640 bytes respectively, excluding indexes and TOAST.

| Live Topics | Role | Custom first / warm median (ms) | Generic first / warm median (ms) | Custom / generic shared hits on last warm sample |
| ---: | --- | ---: | ---: | ---: |
| 256 | Application | 0.587 / 0.384 | 0.647 / 0.462 | 19 / 19 |
| 256 | Admin | 0.239 / 0.207 | 0.093 / 0.100 | 16 / 15 |
| 2,048 | Application | 2.100 / 2.076 | 2.159 / 2.099 | 54 / 86 |
| 2,048 | Admin | 0.108 / 0.071 | 0.150 / 0.199 | 11 / 46 |

The warm samples above had zero shared buffer reads. The larger application's
names query spent more time and buffer hits under both prepared-plan modes.
The admin custom control used `topic_heads_names_idx`. Observed milliseconds
and buffers describe these fixtures.

### Recall measurements

The [Recall job](https://github.com/markhuangai/dense-mem/actions/runs/47020320984/job/143960922835) used source `e47903f16b10adaa0cf0f3a640c25e349342bcbb`, PostgreSQL 18.4 and image `sha256:55de2572837ce90b981a30bc281bcead46149350990b6b4948086b0c7b092b08`. The `search_documents` heap occupied 999,424 bytes. Both sizes, roles and plan modes completed the SQL and shortlist comparisons. The job failed on a subsequent test that constructed a private-space branch directly. The supported service selects branches from the authenticated actor's allowed spaces. The corrected regression verifies two owners through that service.

| Larger scoped Recall probe | Application role, custom / generic | Admin control, custom / generic |
| --- | --- | --- |
| Rare lexical, 1 eligible result | Sequential scan / bitmap on `search_documents_team_space_idx`. Both applied `@@` as a filter. | `search_documents_fts_idx` in both modes. |
| Common lexical, 256 eligible before the limit | 5 and 1 estimated matching rows. The scope scan returned 256 after filtering in both modes. | Sequential scan / `search_documents_fts_idx`. |
| Exact vector | 2,048 eligible rows versus estimates of 38 and 22, with 32,207 and 32,197 buffer hits. | Both modes used `search_documents_source_idx` and visited 2,048 eligible rows. |
| ANN with default costs | Scan and sort in both modes. The larger scope used 26,347 and 26,337 buffer hits. | HNSW in both modes. The candidate index scan returned 99 rows. |
| ANN with sort discouraged | Both modes used HNSW, returned 99 index candidates, and used 2,621 buffer hits. | HNSW remained available. |

The ordinary ANN and exact Recall paths agreed on all 10 eligible IDs and their
order in all eight combinations. Both experiments used the same authenticated
branch boundaries for the application-role observations and checked eligible
hydration. These measurements describe candidate selection on the fixture.
Product retrieval and placement comparisons belong to any later change of
the supported paths.
