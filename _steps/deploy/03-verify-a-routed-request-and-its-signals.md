---
workflow: "deploy"
order: 3
anchor: "verify-a-routed-request-and-its-signals"
title: "Verify a routed request and its signals"
chapter: "Observe"
figure: "Route a production deployment"
caption: "One operation can be followed across its public outcome and operator signals."
guide: "/Telemetry/#observation-surfaces"
question: "Inspect this step"
details: ["Progress, metrics, logs, and protected captures have distinct visibility and retention. Use the runbook to interpret degraded states."]
---

Verify readiness and an authorized MCP request through the public endpoint. Check the team’s last hour of activity and operation logs in Control. If monitoring is enabled, confirm that Prometheus scrapes the protected endpoint and that Grafana shows the team’s traffic.
