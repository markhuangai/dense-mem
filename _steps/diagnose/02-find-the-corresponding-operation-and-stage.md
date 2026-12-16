---
workflow: "diagnose"
order: 2
anchor: "find-the-corresponding-operation-and-stage"
title: "Find the corresponding operation and stage"
chapter: "Inspect"
figure: "Diagnose a memory operation"
caption: "Trusted IDs connect public symptoms to bounded operator records."
guide: "/Telemetry/#operation-logs-and-protected-captures"
question: "Inspect this step"
details: ["A full diagnostic exchange can explain provider or validation failures when its protected capture is complete. Preserve the stated exposure and retention limits."]
---

On deployments with the Workspace redesign, open Logs in Control. Start with the time range and team. Search for a distinctive fragment of the message or error. Percent signs and underscores match literally. For a known request, enter its correlation ID under Filters. Open a result to inspect stage timings and protected details. If the search times out, narrow the time range. Compare the observed status with the model, storage, and search boundaries.
