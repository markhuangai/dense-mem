---
slug: "upgrade-a-database"
area: "operations"
order: 2
title: "Upgrade a database safely"
summary: "Follow a startup upgrade while the previous notes keep their source history."
references: [["Cluster-safe PostgreSQL schema", "/PostgreSQL-Cluster-Safe-Schema/"], ["Upgrade and readiness", "/Operations-Runbook/#startup-and-readiness"], ["Evidence-only cutover", "/Operations-Runbook/#evidence-only-cutover"], ["Offline upgrade procedure", "/Operations-Runbook/#v3-database-entry"]]
covers: ["ops:migrations", "ops:cutover", "ops:storage", "ops:shutdown"]
frames:
  - id: lock
    title: "Coordinate the upgrade"
    behavior: "Stop every writer and test the backup. Start one server with ingress closed. A competing starter must wait for the same database lock."
    mechanics: "In builds with the v3 installer, an older database must finish the pinned v2 route through v2.9.9. Startup checks the schema, Goose history and receipts on the writable primary before taking the lock, then rechecks under the lock and write fences."
    story:
      - ["one", "First server", "Applying schema upgrade", ""]
      - ["two", "Second server", "Waiting for the database lock", "quiet"]
    flow:
      - ["one", "Startup runner", "Acquire migration lock", "gate"]
      - ["db", "Shared database", "Apply the next version", "result"]
      - ["two", "Waiting starter", "Continue after compatible state", ""]
    fields: ["migration-id", "ready-status"]
  - id: preserve
    title: "Keep the original sources"
    behavior: "The rehearsal note and its source are still available after the upgrade."
    mechanics: "The offline migration from v2.9.9 or a supported RC including v2.9.10-rc.18 preserves accepted Evidence, ownership, replay receipts and equivalence groups. The private memory upgrade preserves team job permissions and removes private notes from permanently deleted teams. Verify the active team and its jobs after a cold restart. Restore the tested backup only before reopening writes. Repair forward afterward."
    story:
      - ["room", "Original Evidence", "$room", "result"]
      - ["groups", "Equivalence groups", "Preserve current history", "quiet"]
    flow:
      - ["room", "Protected canonical data", "Retain Evidence and provenance", ""]
      - ["groups", "Worker settings", "Verify enabled and paused states", "gate"]
      - ["one", "Operator", "Verify restart and readiness", "result"]
    fields: ["migration-id", "source-item"]
sources: [["Historical SQL and recovery", "migrations/postgres/README.md"], ["Runtime lifecycle", "cmd/internal/serverapp/server.go"]]
---
