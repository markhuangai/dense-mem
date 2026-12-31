---
slug: "control-teams"
area: "control-portal"
order: 1
title: "Set up a team"
summary: "Create a team and grant the assistant a scoped credential."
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
sources: [["Control Portal workspaces", "web/src/App.tsx#L297-L308"], ["Control credential routes", "internal/http/control_portal.go#L177-L181"]]
---
