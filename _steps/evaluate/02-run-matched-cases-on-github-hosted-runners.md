---
workflow: "evaluate"
order: 2
anchor: "run-matched-cases-on-github-hosted-runners"
title: "Run scoring on GitHub-hosted runners"
chapter: "Execute"
figure: "Run a public QA evaluation"
caption: "By default, both readers share the initial search. Split jobs search independently."
guide: "/Evaluation/#matched-campaign-and-comparison"
question: "Inspect this step"
details: ["The default route accepts 4 to 10 workers. A split trial uses six workers per job, with up to three jobs at once."]
---

Dispatch Run evaluation from main, or use Production image E2E on your validated PR head. Only the latter accepts `recall_trial=split`, and only for live scoring. Omit the selector for fixtures. Verify the pinned source and image in each result.
