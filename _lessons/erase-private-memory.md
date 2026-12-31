---
slug: "erase-private-memory"
area: "workers"
order: 3
title: "Erase a private memory space"
summary: "Follow an owner’s request from the initial acknowledgement to the verified outcome."
references: [["Owner-facing erasure", "/Portals-And-API-Keys/#private-memory-erasure"], ["Operator erasure controls", "/Operations-Runbook/#private-memory-erasure"], ["Configuration", "/Configuration/"]]
covers: ["worker:private-memory", "worker:private-retention", "portal-api:private-erasure", "ops:privacy"]
frames:
  - id: request
    title: "Ask to erase private memory"
    behavior: "Maya requests erasure of her own private memory and confirms the action."
    mechanics: "The service checks that Maya owns the selected space, seals it against stale writes and queues an erasure for that generation."
    story:
      - ["space", "Maya", "Erase my private memory", ""]
      - ["operation", "Request status", "Queued", "gate"]
    flow:
      - ["space", "Authenticated target", "Exact private space", ""]
      - ["operation", "Durable operation", "Accepted for processing", "result"]
    fields: ["erase-confirm", "erase-id"]
  - id: verify
    title: "Wait for the worker"
    behavior: "Maya checks the erasure status to see when the job has finished."
    mechanics: "The worker removes covered data and local migration copies, then verifies the purge. Completion applies only to this installation."
    story:
      - ["operation", "Erasure status", "Checking the requested space", ""]
      - ["verified", "Owner’s status", "Completed", "result"]
    flow:
      - ["operation", "Authorized private generation", "Sealed for erasure", "gate"]
      - ["verified", "Verified purge", "Operation completed", "result"]
    fields: ["erase-id", "erase-status"]
  - id: retention
    title: "Run a retention policy"
    behavior: "An operator can configure how long eligible private memory is kept."
    mechanics: "The scheduler records which spaces qualify under the local retention policy. The same worker processes and verifies each queued erasure."
    story:
      - ["policy", "Retention setting", "30 days for this example", ""]
      - ["operation", "Eligible private memory", "Selected for erasure", "result"]
    flow:
      - ["policy", "Runtime retention policy", "Calculate age cutoff", ""]
      - ["operation", "Retention run", "Queue eligible operations", "result"]
    fields: ["retention-days", "erase-id"]
sources: [["Seal the private space", "internal/privacy/postgres/store.go#L716-L736"], ["Purge and verify", "internal/privacy/postgres/store_operations.go#L517-L550"], ["Worker and retention scheduler", "internal/privacy/service/service.go#L309-L321"], ["Owner’s operation status route", "internal/http/user_portal_routes.go#L72-L73"]]

---
