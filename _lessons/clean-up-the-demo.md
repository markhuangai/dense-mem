---
slug: "clean-up-the-demo"
area: "workers"
order: 6
title: "Clean up the hosted demo"
summary: "See why a demo key can expire before the data is removed."
references: [["Hosted demo", "/Hosted-Demo/"]]
covers: ["worker:demo-cleanup", "profile:demo"]
frames:
  - id: start
    title: "Open a temporary workspace"
    behavior: "Maya starts a 24-hour trial with disposable notes and sees when her key expires."
    mechanics: "The demo creates an isolated team and key. Versions with trial cleanup register the deadline when creating the team."
    story:
      - ["demo", "Hosted demo", "Start temporary workspace", ""]
      - ["team", "Workspace", "Expires at 15:00 UTC", "result"]
    flow:
      - ["demo", "Demo provisioner", "Create disposable team", ""]
      - ["team", "Trial", "Record deadline", "result"]
    fields: ["demo-expiry"]
  - id: expire
    title: "Access ends first"
    behavior: "At 15:00 Maya loses access. Her notes may still be waiting for cleanup."
    mechanics: "The worker checks at startup and every ten minutes. It revokes access first. Versions with trial cleanup then check holds and remove eligible private and shared data from the database. Failures are retried."
    story:
      - ["team", "Demo workspace", "Expired", "quiet"]
      - ["cleanup", "Access", "Key no longer works", "result"]
    flow:
      - ["team", "Demo expiry", "Reached deadline", ""]
      - ["cleanup", "Demo worker", "Revoke, check holds and retry as needed", "result"]
    fields: ["demo-expiry", "control-team"]
sources: [["Demo worker", "cmd/demo-server/main.go"], ["Demo cleanup loop", "cmd/internal/demo/service/cleanup.go"]]
---
