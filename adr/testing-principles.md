# Testing principles

What would demonstrate that a supported behavior works and fails safely?

- Status: Accepted

## Decision

Exercise the real decision at the narrowest layer that can prove it. For
each new or changed externally observable behavior with a supported local
production-entry harness, require both a positive Compose or UAT case and
a distinct adverse case. Map the behavior to the concrete assertions in
the PR.

## Rationale

A service can select the right owner in a unit test while a production route
passes the wrong identity to PostgreSQL. A successful request alone will
not expose that mistake. Automated acceptance has to cover both the intended
result and the boundary that keeps another caller's data safe.

## Choose the proof

| Claim | Evidence required |
| --- | --- |
| A rule accepts or rejects the right input | Focused tests of actual policy, validation and error classification, including a counterexample |
| A write is atomic, replayable or isolated | Real PostgreSQL with the relevant constraints, transactions, locks, role and row-level security |
| A migration can resume or a concurrent worker stays fenced | Populated PostgreSQL fixtures, interruption or a real race, and checks on retained data and outcomes |
| A public MCP, HTTP or browser operation works | Supported production entry point with real authentication, composition, persistence and serialization where applicable |
| Retrieval or placement quality is preserved | Measured results on the applicable hosted evaluation, alongside functional checks |

Use real PostgreSQL for `pgvector`, idempotency, cross-profile behavior and
concurrency. A deterministic HTTP fixture may stand in for the upstream model
service. Keep server validation and domain policy real. Simulating a transport
failure can prove how a required failure propagates. It cannot prove live model
quality.

## Positive and adverse cases

For a shared correction, show that the authorized owner can supersede the
intended Evidence and retain its lineage. Then have another member who can
read the item attempt the same mutation. Check the denial and the unchanged
record. Include a third actor from another team to check that neither content
nor existence leaks. Use actual team and profile boundaries.

Choose the adverse case for the risk. Examples include a malformed provider
response with zero partial commit, cancellation that releases capacity and
an interrupted upgrade that resumes without duplicating data. Each assertion
must be capable of failing if the corresponding guarantee disappears.

Existing scenarios count when their setup reaches the changed path. One
scenario can host several distinct cases. Documentation, tests, internal
changes and behavior-preserving refactors with no affected public guarantee
need no new production scenario.

## Evaluation and release evidence

Evaluation measures quality independently of PR readiness. Live runs use
provider capacity and can incur charges. Start or retry a live or fixture run
only on explicit user request through the standalone manual workflow.
CI, production-image E2E and release validation never launch evaluations.
PRs need neither an evaluation nor a waiver. Claims about preserved quality
still require measured evidence.

Run campaigns and benchmarks only on GitHub-hosted runners. Preserve source
identities, limitations and unavailable measurements.

Tie results to the tested source, selections and image. A registered case can
still be skipped. A focused pass leaves the full final-head gates in place.
Follow the [execution rules](../AGENTS.md#change-and-test-workflow) and
[evaluation procedure](../tests/eval/README.md#run-an-evaluation) for current
commands and evidence.
