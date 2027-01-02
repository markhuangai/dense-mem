# PostgreSQL verification for Evidence grouping

The worker discovers current Evidence in a shared space and selects neighbors
from the active search index. Publication rechecks the caller, space generation,
source fingerprints, group versions and batch lease. A completed comparison
and its receipt commit together. Recall rechecks the source dependencies of
each group inside the transaction that selects the Evidence.

## Run the checks

Run these commands from the repository root. The integration suite uses a
disposable PostgreSQL 18 cluster with pgvector. It needs a working Docker
daemon. Model responses come from a local HTTP fixture.

```sh
go test ./internal/equivalence/postgres -count=1
env -u DATABASE_URL DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 \
  go test -tags integration ./internal/equivalence/postgres -count=1 -timeout 8m
```

- `TestIncrementalEquivalence` checks vector selection, the provider response,
  publication, replay, lease rejection and completion of remaining work.
- `TestEquivalenceRecallRetainsAuthorBoundaries` checks two writers, a reader
  on another team and a withdrawal. An obsolete group cannot hide the
  remaining writer's Evidence.
- `TestEquivalenceMaintenancePrivateGenerationAndABCIsolation` covers private
  records, a separate team and a change of shared-space generation.
- `TestEquivalenceMaintenanceRetryScopeAndExpiry` distinguishes a dispatched
  request with unknown usage from an untouched item in the same expired batch.
  Only the affected item can enter the retry run.
- `TestEquivalenceMaintenancePauseCommandsAndWindows` checks pause replay,
  provider admission, draining and the settings frozen for each window.

A filtered test run does not establish that all database checks passed. Check
the test output for skips and verify that the disposable cluster shut down.
