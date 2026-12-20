---
workflow: "evaluate"
order: 2
anchor: "run-matched-cases-on-github-hosted-runners"
title: "Run scoring on GitHub-hosted runners"
chapter: "Execute"
figure: "Run a public QA evaluation"
caption: "Check the scoring method and pinned image in the run summary."
guide: "/Evaluation/#matched-campaign-and-comparison"
question: "Inspect this step"
details: ["Use four to ten workers per dataset. The default is four."]
---

Dispatch **Run evaluation** only on explicit request. From `main` or your PR branch, select a preview, prerelease or release image. Each dataset gets one job. Single-call and multi-turn answers use the same initial Recall and server settings. CI and E2E run separately.
