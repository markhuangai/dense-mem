---
slug: "control-settings"
area: "control-portal"
order: 5
title: "Tune the service settings"
summary: "See what changes when an operator saves a deployment setting."
references: [["Configuration", "/Configuration/"], ["Multi-hop Recall", "/Configuration/#evidence-led-follow-up-searches"], ["Telemetry", "/Telemetry/"], ["Optional decisions", "/Vector-Search-And-Ranking/#optional-typed-reranking"]]
covers: ["control:config", "control-config:general", "control-config:sso", "control-config:operation-logs", "control-config:audit-logs", "control-config:recall", "control-config:recall-feedback", "control-config:telemetry-pricing", "control-config:decisions"]
frames:
  - id: general
    title: "Choose how activity is displayed"
    behavior: "An operator chooses the time zone for service activity."
    mechanics: "Open Administration → Service settings and search for Service time to change the display time zone. Sign-in & endpoints shows the public base URL, employee callback, OAuth authority and grant count."
    story:
      - ["operator", "Service time", "Select time zone", ""]
      - ["display", "Activity display", "Use saved time zone", "result"]
    flow:
      - ["operator", "Settings request", "Validated value", ""]
      - ["display", "Runtime setting", "Current time zone or public base URL", "result"]
    fields: ["timezone", "mcp-base"]
  - id: retention
    title: "Set what diagnostics to keep"
    behavior: "The operator sets separate windows for operation logs and audit events."
    mechanics: "Open Log retention from Logs or find it in Service settings. Compare saved or inherited values with the effective limits. Review changes before saving. Shorter retention can permanently remove older logs across all teams. The storage threshold can pause operation logging. In builds with audit retention, choose Audit log retention separately. Review the permanent deletion warning before saving."
    story:
      - ["logs", "Log retention", "Keep for 30 days", ""]
      - ["usage", "Feedback collection & retention", "Control collection and retention", "gate"]
    flow:
      - ["logs", "Feature settings", "Persist the retention policy", ""]
      - ["usage", "Diagnostic services", "Apply saved policy", "result"]
    fields: ["log-retention", "audit-retention", "pricing"]
  - id: multi-hop-recall
    title: "Choose whether Recall may follow a clue"
    behavior: "An operator permits extra model assessments and targeted searches for all teams."
    mechanics: "Open Recall in Service settings, not Feedback collection or Model decisions. Multi-hop Recall defaults to off. Review and save changes; the next Recall on any replica sees the setting without a restart. An invalid entry stays off until a deliberate save repairs it."
    story:
      - ["operator", "Multi-hop Recall", "Review and save on or off", ""]
      - ["search", "Next Recall", "Use the newly saved value", "result"]
    flow:
      - ["operator", "Private Control Portal", "Persist the service-wide switch", ""]
      - ["search", "Authorized request", "Read once before optional provider work", "gate"]
  - id: decisions
    title: "Review the optional decisions"
    behavior: "The operator checks which extra model decisions are enabled."
    mechanics: "Open Model decisions to review switches, token limits and provider status. Model pricing and Feedback collection & retention have separate editors."
    story:
      - ["decision", "Model decisions", "Retrieval relevance off", ""]
      - ["provider", "Assistant search", "Regular ranking remains available", "result"]
    flow:
      - ["decision", "Decision task policy", "Read the task switch", ""]
      - ["provider", "Recall service", "Use optional decision when configured", "gate"]
    fields: ["decision-task"]
sources: [["Service-wide Recall switch", "web/src/control/RecallConfigPanel.tsx#L39"], ["Control settings sections", "web/src/control/ConfigPanel.tsx#L119"], ["Employee callback and authority", "web/src/control/ConfigPanel.tsx#L231"]]
---
