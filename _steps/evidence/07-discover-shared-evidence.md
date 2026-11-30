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
details: ["A pause stops background admissions while enabled foreground assignment and Topic reads continue.","The scheduler discovers eligible older Evidence and the direct members of Topics that were materially edited or retired. A new Topic does not requeue existing Evidence. It checks source and Topic revisions before starting provider work."]
refs: ["internal/topics/postgres/maintenance_discovery.go:18","internal/topics/maintenance.go:206","internal/topics/MANAGEMENT.md:29"]
guide: "/Topics-And-Organization/"
---

A periodic scheduler revisits eligible Evidence, merges duplicate Topics, and places Topics under broader Topics. It processes bounded pages and records its progress.

The worker looks within the current shared generation. E1, E2, and E3 can be reassessed as their inputs change. Private session excerpts stay in the owner’s private space.
