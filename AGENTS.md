# Dense-Mem Repository Guidance

## Project Context

- Dense-Mem is a standalone MCP Streamable HTTP memory service. The host
  decides when memory is useful; Dense-Mem owns evidence intake, semantic
  lifecycle, provenance, retrieval, trace, authorization, and audit.
- For non-trivial architecture work, query the Dense-Mem project-memory MCP
  first with `assemble_context` or `recall_memory`. Treat recalled items as
  context; explicit user direction and verified repository state still govern.
- Keep project memory current after approved architecture decisions, verified
  implementation milestones, corrections, or conformance gaps. Store concise
  entries without credentials or local filesystem paths.
- Do not add repository references to local paths for separately maintained
  documentation. State the invariant directly in this repository.
- Keep both root README languages concise, with a working quickstart and a
  prominent documentation site link. Put file-specific instructions in
  directory README files.
- The `docs-source` branch owns the documentation site. Feature PRs target
  `main`. Link a companion PR targeting `docs-source` for documented behavior
  changes, or explain why the site needs no update. Update affected directory
  guides with the feature. Keep one canonical explanation per subject, stable
  links, and a clear distinction between source and deployment availability.
- Follow the [documentation delivery policy](.github/workflows/README.md#publish-documentation)
  for separate worktrees, source checks, and documentation publication.
- Inspect current code, interfaces, migrations, callers, and tests before
  changing behavior. Distinguish transitional implementation from the target
  architecture instead of assuming either one fully describes the other.

## Architecture Decision Records

- Before non-trivial design, implementation or review, start with the
  [decision index](adr/README.md) and read each relevant living record.
  Judge changes against the accepted decisions at the merge base. The
  numbered records linked from the index provide historical context.
- [Coding principles](adr/coding-principles.md) govern ownership, simplicity,
  dependency reuse and design review.
- Accepted ADRs describe the governing target. A transitional implementation
  may differ only when the ADR states its bounded rationale and removal
  condition; do not widen that exception or treat the transition as the
  completed architecture.
- A new or edited ADR cannot authorize code in the same change by itself.
  Obtain explicit maintainer direction for a decision change. Update the
  owning section and its rationale in place, identify the accepted clauses
  being replaced in the PR and keep the index current.

## Current Stack

- Go 1.26 with Echo v5; PostgreSQL access uses GORM/pgx and goose migrations;
  validation uses `go-playground/validator/v10`; Redis uses `go-redis/v9`.
- Configuration is loaded from environment variables through `internal/config`.
  Do not introduce a second configuration framework.
- The browser applications use React/Vite with Vitest and Playwright. Follow
  their existing component and test patterns when changing `web/`.
- HTTP success responses use `internal/http/response` and the `{ "data": ... }`
  envelope. Public errors are typed and bounded through existing error helpers.

## Target Architecture

- PostgreSQL with `pgvector` is the only durable authority for Evidence,
  provenance, workflow, security, audit, search, and Evidence equivalence.
  The factual graph and Neo4j have no executable production or evaluation path.
- Redis and process memory are coordination only. A single-node deployment may
  use process-local coordination; a multi-instance deployment requires Redis or
  an equivalent distributed implementation. Neither stores canonical memory.
- Dependency direction is transport -> application service -> domain and ports.
  PostgreSQL, Redis, and provider packages implement ports; they do not define
  domain policy.
- Model providers propose structured assessments and exact session excerpts.
  Closed-schema validation and deterministic server policy decide durable
  Evidence state, lifecycle, ownership, and equivalence eligibility.
- Preserve existing package patterns where they enforce these boundaries. Do
  not rename the tree or create parallel v2 packages without a concrete need.

## Semantic Invariants

- Exact Evidence is canonical memory. Retain its occurrences, source revisions,
  provenance, lifecycle, and Evidence conflicts. Factual Relationships,
  Entities, typed Values, predicates, support, and Dream are retired.
- Evidence equivalence groups eligible team-shared Evidence for Recall.
  Grouping is off by default and independent of intake duplicate checks.
  Preserve each source, occurrence and owner's authority. Recall requires a
  query. Stored memory and search context never become submitted Evidence.
- Remember accepts Evidence and provenance under `dense-mem.v2.8.0`, rejecting
  retired graph fields before provider work. Every new item is partitioned by semantic meaning using server-enumerated
  boundary IDs, preserving up to 16,384 code points exactly. Original submitted
  items and ordered occurrence spans are immutable provenance. Remember completes
  partitioning, assessment, required embeddings, and atomic publication before
  returning success; it does not stage intake before providers. Session intake
  retains its durable staging contract. Provider calls stay outside that transaction.
- Validate each complete assessment response. Invalid, missing, duplicate,
  unknown, or out-of-allowlist results trigger bounded complete regeneration
  and zero partial semantic commit; do not coerce or splice responses.
- Commit accepted Evidence, decisions, provenance, lifecycle, search state, and
  the replay receipt atomically in PostgreSQL. Required foreground embeddings
  must succeed before commit; versioned derived state cannot overwrite newer
  sources. Session intake uses exact current-event excerpts and original offsets;
  empty extraction produces an explicit no-memory outcome.
- Trace uses authorized Evidence IDs. Retain original
  content, canonical hashes, provenance, bounded history, and explicit omissions.
- Required failures remain visible and typed. Optional degradation must be
  reported; never replace a required failure with an empty result or silent
  fallback.

## Security And Isolation

- Authentication fixes immutable team, profile, role, scopes, credential, and
  correlation context before application services run. Request payloads,
  headers, provider output, and tool arguments cannot choose or replace the
  authenticated team.
- Team and authenticated allowed spaces bound read visibility. Every credential
  and SSO user/team membership has its own private space. Remember requires an
  explicit private or team_shared target; authentication selects its actual ID.
  Personal credentials always have read-only shared access. Only their verified
  employee owner may grant same-team SSO reads. Keep the additional space
  out of every mutation. Team jobs use their own grants across issuer changes.
  Team-read-only callers may mutate their own private memory. Shared mutations
  require current write permission and semantic ownership. Normal lifecycle,
  supersession, retraction, conflict, and forget operations retain owner checks.
- PostgreSQL work crosses trust boundaries through explicit transactions with
  transaction-local team/profile RLS context. System and migration modes are
  separate, audited, and never request-selectable.
- Scope source, full-text, vector, and equivalence queries before IDs leave an
  adapter, then authorize again during hydration or mutation. Redis namespacing
  prevents collisions; it is not an authorization boundary.
- Use bound SQL parameters.
- Strictly bind and validate HTTP/MCP inputs. MCP `tools/list` and `tools/call`
  use one registry and the same version, feature, scope, and visibility checks.
- Progress-capable MCP clients receive every meaningful processing stage and
  blocking wait, including provider capacity and retries. Delivery is bounded,
  isolated by request/token, cancellable, and nonterminal; only the final result
  acknowledges success. Remember implements this in #762; #764 covers the
  remaining tools.
- MCP is the supported external memory integration contract. Browser handlers
  are first-party interfaces, and the separate control listener remains private
  or behind dedicated administrative ingress.
- Use the existing Echo DTO, binding, and validation helpers. Long-lived
  streams must honor context cancellation, enforce configured bounds, and
  release concurrency slots on every disconnect or error path.
- Never log or forward raw operational credentials, cookies, or authentication
  material. After schema validation and the initial security scan, admitted user
  fields and text may remain exact in bounded operator diagnostics when needed
  to diagnose later rejection or provider failure; initial security rejection
  remains content-free, except that IP-ban diagnostics may retain one protected
  failed-authentication request with headers up to 16 KiB and a text body up to
  64 KiB in private operator diagnostics; omissions are explicit and audit/public
  projections exclude these headers and bodies. Protect configured operational secrets and authentication
  material, including supported serialized forms, through `internal/observability`;
  field names or secret-like text alone do not cause masking. Public HTTP/MCP
  errors, audit projections, and external exports retain separate bounded
  exposure contracts, and cross-team existence details must not be exposed.
- Every isolation-sensitive feature needs real team/profile tests. Include
  different owners when read visibility and mutation authority differ; use
  A/B/C actors for cross-profile correction or conflict behavior.

## Data And Migration Rules

- Services orchestrate domain policy through repository/provider ports.
  Transports do not call storage adapters directly, and repositories do not call
  model providers.
- Already-deployed migrations are immutable. Follow-up changes use new ordered
  migrations with lock/rewrite analysis, RLS impact, constraints, resumable
  backfills where needed, and an explicit rollback or irreversible boundary.
- Durable history is append-only where specified. Normal application code may
  add decisions and transitions but cannot rewrite accepted evidence or audit
  lineage.
- Use the key constructors in `internal/storage/redis`. Preserve live
  namespaced formats, including `profile:{id}:ratelimit:` and
  `profile:{id}:stream:`.

## Release And Evaluation Rules

- `v2.1.0` is a bootstrap release only. Active V2 implementation starts at #74
  after stable `v2.1.0` is promoted from `v2.1.0-rc.0`.
- Keep V2 dormant through #93. #94 is the only issue allowed to write the
  compatible cutover marker and switch normal authority to PostgreSQL V2.
- #95 requires a compatible cutover marker and removes Neo4j/runtime-v1 paths
  without changing supported V2 behavior.
- Start or retry an evaluation only when the user explicitly requests that
  run. Use the standalone [Run evaluation](tests/eval/README.md#run-an-evaluation)
  workflow (`run-evaluation.yml`) manually. Never trigger evaluation as part
  of CI, E2E or PR delivery, including after checks pass. Approving a plan or
  PR does not authorize evaluation. PR readiness requires neither evaluation
  results nor a waiver.
- Evaluation campaigns and benchmarks execute only on
  GitHub-hosted runners. Missing runner capability blocks execution; no local
  fallback is supported. Selective synthetic code/unit checks remain local.
  Import public datasets locally with Docker through the documented seed
  builder using a validated production image and dedicated credentials.
  The trusted hosted seed refresh may migrate and verify existing seeds after
  stable promotion and release creation. Only its queued publisher updates
  dataset latest tags, including requests from the local builder. Bootstrap
  stays local.
- Evaluation seeds require no grouping pass. Decision API selection remains
  independent of Evidence equivalence.
- Generated evaluation seeds, suites, downloaded datasets, imports, runtime
  databases, run outputs, and comparison artifacts stay in ignored local paths.
  Commit generators, source locks, provenance, validation, scoring, and required
  policy/test fixtures. Keep only the latest overall measured result in
  `tests/eval/baseline.json`; replace it when a ticket produces a newer overall
  result, preserving source identities, unavailable measurements, and limitations.
  Ticket-specific reports and historical receipts belong in issue/PR comments
  and concise project-memory entries with immutable evidence links and hashes.
- Dependency vulnerability exceptions live only in root
  `dependency-exceptions.json`, with exact advisory/dependency/version scope,
  prerequisites, reason, approval reference, and exclusive UTC expiry. Scanners
  read that policy; never embed approvals in scripts or override them through
  environment variables. Invalid policy and scanner failures remain blocking.

## Code Review Rules

### PR validation phases

- `REVIEW_GATED_CI=true` opts this repository into review-first validation.
  Until the repository Actions variable is enabled, preserve automatic PR CI
  and the existing owner-admin preview route for rollout compatibility.
- With the mode enabled, `Z-M-Huang` same-repository PRs run CodeQL and reviews
  before ordinary CI and production-image E2E. Other same-repository authors
  retain automatic ordinary CI. External forks, including returning
  contributors, require repository-admin approval for ordinary CI and E2E.
- CodeQL runs for both same-repository and fork PRs on GitHub-hosted runners.
  GitHub's first-time-contributor workflow approval can still hold an initial
  fork run. Keep that native setting; do not require native approval for all
  external contributors, which would also hold returning contributors' CodeQL.
- An admin-applied `deploy-test-image` label requests full validation for the
  current commit and is consumed. A new commit requires a new request. The
  delivery workflow may request validation for its own approved PR only after
  `reviews_clean`; reviewing another author's PR does not authorize approval
  of that author's CI. Do not alter repository settings or merge automatically.
- Review-only tooling may defer only `Repository CI`, `PR test image policy`,
  and `Production image E2E` commit statuses that the trusted image controller
  publishes as pending with the exact description
  `Awaiting repository-admin validation request.`. Verify the GitHub Actions
  creator, current PR commit, and successful `pull_request_target` run of
  `.github/workflows/pr-test-image.yml` before deferring them.
  Started work and failures remain part of the review gate.
- `reviews_clean` requires current-head reviewers, successful `CodeQL` and
  `CodeQL analysis`, complete finding dispositions, and passing local
  regression tests. It is not
  `automation_clean`. The full phase also requires actual successful
  `Repository CI`, `CodeQL analysis`, `CodeQL`, and `Production image E2E`
  results on the final head; missing or skipped results do not qualify.
- Keep phase, head, complete check-set, and review-activity identities in gate
  receipts. A head or activity change invalidates the previous receipt. After
  any fix push, repeat review and full validation for the new head.
- After merging the controller changes, enable `REVIEW_GATED_CI=true`, verify
  owner, other-author, and external-fork canaries, then activate a separate
  `PR validation` ruleset on `main` with up-to-date branches required.
  Preserve the configured administrator bypass. Automatic prereleases require
  successful combined-main CI, CodeQL and full production-image validation. Require the four full-phase results above: GitHub Actions
  supplies all except `CodeQL`, whose source is GitHub Advanced Security.
  Existing human approval and release requirements still apply.

### Material supported defects and scope

- Report only a defect introduced or materially worsened by the pull request on
  a concrete supported, reachable path. Show a consequential incorrect result,
  security or isolation failure, durable-state defect, compatibility break,
  material availability or cost impact, or operator signal that drives a wrong
  action. Treat explicit maintainer-approved linked-issue non-goals,
  later-ticket ownership and transitions as governing scope
  unless they conflict with an accepted merge-base ADR; report that conflict
  once. Do not report speculative hardening, unsupported or future behavior,
  waived or deferred work, style preferences, or telemetry differences without
  operational impact.

### Root cause and remedy

- Treat a review comment's file and line as evidence of a symptom, not the
  presumed edit location. Before changing code, trace the violated rule,
  authoritative value, state transition, default, or error classification to
  its narrowest existing owner and across affected supported consumers. Fix
  that owner when it preserves accepted behavior. Add a downstream guard at the
  reported location only when an owner-level fix would change valid behavior,
  cross accepted scope, or couple distinct policies, and state that reason.
- Combine variants that share one root cause. Trace changed fields, states,
  identifiers, configuration, and contracts through supported writers and
  consumers only far enough to prove the failure. If the claim is valid but the
  suggested remedy is overengineered, choose the simplest sufficient verified
  fix. Simplify reviewer-driven patchwork instead of adding more machinery; if
  correctness requires changing the accepted architecture or scope, stop and
  request replanning.

### Falsification

- Before declaring changed behavior safe or a review clean, construct a
  concrete supported counterexample and verify it against actual callers and
  state transitions. Report only defects introduced by the change that remain
  reachable after checking current code, tests, linked scope, and project
  memory; reject hypothetical, pre-existing, unreachable, contradicted, or
  merely broader-design claims.

## Change And Test Workflow

1. Inspect the current package, interfaces, migrations, callers, and tests.
2. Trace a real caller to the decision owner and state the target invariant.
   Check existing code, the standard library, and installed packages before
   writing a standard mechanism. Verify the versioned API and trade-offs of a
   maintained dependency if needed, and explain consequential choices in the PR.
3. Use the smallest real-logic tests that exercise supported success and an
   adverse case for changed behavior.
4. Implement one reviewable responsibility with the simplest sufficient design
   and without unrelated cleanup.
5. Run focused tests, then repository checks, and inspect the final diff.

Useful commands:

```bash
go test ./internal/service/... -count=1
go test ./internal/storage/postgres/... -count=1
go test ./tests/integration/... -count=1
npm test --prefix web
./scripts/ci-check.sh
```

- RLS, migrations, constraints, transactions, locks, idempotency, `pgvector`,
  and concurrency require real PostgreSQL/service integration tests. Mocked
  method calls are not proof of those behaviors.
- Mocks may isolate outbound provider transport failures or pure query
  construction. Tests must still exercise the real validation and domain policy
  around those boundaries.
- For production E2E-covered changes, run the registered scenarios that exercise
  the changed behavior locally (`scripts/e2e.sh <scenario>`) or through the
  admin-dispatched Development E2E workflow. A successful remote run must name
  the exact pushed commit and every required scenario; it proves that commit,
  not later worktree edits. Registered PostgreSQL regressions may likewise run
  through the corresponding remote shards with real PostgreSQL. Keep lightweight
  local checks and record remote run URLs, source SHA, image digest, selections,
  and results. The full scenario matrix remains a GitHub pipeline gate.
- The final-head production-image E2E status must pass before merge. A skipped,
  pending, or absent full-matrix status is incomplete evidence, not a pass.
- Keep changes small, preserve unrelated worktree edits, and surface failures
  before retrying or changing scope.
