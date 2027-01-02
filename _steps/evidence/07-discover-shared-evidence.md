---
workflow: "evidence"
order: 7
anchor: "discover-shared-evidence"
legacy: "step-7"
title: "Pick up eligible shared Evidence"
chapter: "Organize"
figure: "The maintenance worker"
scene: "discover"
fallback: "The worker reads eligible shared Evidence from the current generation."
caption: "The worker can organize the current shared generation. Private Evidence stays within its own space."
question: "What happens while maintenance is paused?"
details: ["Pausing prevents new background admissions. Existing eligible groups remain usable while equivalence is enabled."]
refs: ["internal/equivalence/maintenance.go:94"]
guide: "/Recall-Ranking/#evidence-equivalence"
---

When enabled, the worker checks eligible shared Evidence for equivalent meanings. It processes bounded pages and records its progress.

The worker looks within the current shared generation. The worker compares eligible pairs from E1, E2 and E3. Private session excerpts stay in the owner’s private space.
