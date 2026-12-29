---
slug: "control-teams"
area: "control-portal"
order: 1
title: "Set up a team"
summary: "Create a team, grant a scoped credential, and review a move to another installation."
references: [["Portals and API keys", "/Portals-And-API-Keys/"], ["Request lifecycle and security", "/Request-Lifecycle-And-Security/"], ["Configuration", "/Configuration/"]]
covers: ["control:all-teams", "control:overview", "control:credentials", "control:settings"]
frames:
  - id: create
    title: "Create the team"
    behavior: "An operator makes a private workspace for the band in the Control Portal."
    mechanics: "On deployments with the Workspace redesign, each page has one menu entry. Open All teams to create or select a team. Check its name before opening Credentials, Remember history, Evidence conflicts or Team settings. Each team has its own administrative URL."
    story:
      - ["operator", "Control Portal · All teams", "Create Band", ""]
      - ["team", "New team", "Band", "result"]
    flow:
      - ["operator", "Operator authorization", "Control session", "gate"]
      - ["team", "Team record", "Stable server-issued ID", "result"]
    fields: ["control-team"]
  - id: grant
    title: "Choose credential access"
    behavior: "The operator creates the band assistant’s credential with the access it needs."
    mechanics: "Credential creation fixes role and grants. The server resolves the private space and shared access from the authenticated credential."
    story:
      - ["team", "Band workspace", "Credentials", ""]
      - ["key", "Band assistant", "Selected read and write grants", "result"]
    flow:
      - ["team", "Selected team", "Scope the creation route", ""]
      - ["key", "Credential record", "Identity and effective access", "result"]
    fields: ["credential", "private-read", "control-team"]
  - id: transfer-review
    title: "Review an existing team's move"
    behavior: "On a deployment containing team transfer, the operator selects the band team on the destination and reviews the complete scope."
    mechanics: "The source first limits which teams can be previewed. The destination starts with no selection and requires current compatibility results before confirmation."
    story:
      - ["operator", "Destination Control Portal", "Import from another host", ""]
      - ["team", "Allowed source team", "Select Band and check compatibility", "gate"]
      - ["review", "Transfer summary", "Contents, access and setup", "result"]
    flow:
      - ["operator", "Authenticated operator", "Current local session", "gate"]
      - ["team", "Explicit team selection", "One authorized team", ""]
      - ["review", "Current review", "Await scope confirmation", "result"]
    fields: ["control-team"]
  - id: transfer-handoff
    title: "Confirm, pause and hand over"
    behavior: "The operator confirms the reviewed scope, approves the source pause and later authorizes handoff when the destination is ready."
    mechanics: "Servers transfer and checkpoint directly. A search rebuild requires its own informed approval. The source remains inactive after handoff, and clients reconnect to the destination."
    story:
      - ["review", "Confirmed scope", "Start on the destination", "gate"]
      - ["source", "Source Control Portal", "Approve pause and later handoff", ""]
      - ["team", "Destination band team", "Ready after verified activation", "result"]
    flow:
      - ["review", "Confirmed current review", "Create one job", "gate"]
      - ["source", "Source approval", "Pause and transfer", ""]
      - ["team", "Verified handoff", "Activate the destination", "result"]
    fields: ["control-team", "credential"]
sources: [["Control Portal workspaces", "web/src/App.tsx#L300"], ["Control credential routes", "internal/http/control_portal.go#L182-L187"], ["Transfer selection and confirmation", "web/src/control/TeamTransferPanel.tsx#L36"], ["Control transfer approvals", "internal/http/control_team_transfer.go#L580"]]
---
