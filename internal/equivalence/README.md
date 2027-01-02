# Evidence equivalence

The background worker compares eligible, current shared Evidence in one team
and space generation. It uses the active Evidence search vectors to find
nearby passages. A matching vector alone never establishes equivalence.

A comparison preserves the original Evidence, its occurrences and authors.
The worker compares meaning in both directions, respects differences in
source context and verifies proposed groups against their existing members.
Conflicting pair decisions block publication. The server checks the source
fingerprints and current versions again before committing a group revision
and its receipt.

The maintenance configuration controls scheduling and concurrency. A pause
stops new admissions while dispatched calls reconcile. Admission, leases,
attempts and outcomes are durable. A retry selects failed work from the
chosen run. The separate Evidence equivalence Decision preference selects
the configured Decision provider for comparisons. Otherwise the worker uses
the generation provider. Intake duplicate resolution remains independent.

Recall uses current authorized members only. One representative can carry
alternate Evidence IDs. A changed or withdrawn source invalidates stale
grouping without withdrawing the other authors' reports.
