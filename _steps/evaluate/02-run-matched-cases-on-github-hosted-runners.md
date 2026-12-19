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
details: ["The shared route defaults to four workers. Reranking requires six workers per job and can run up to three jobs at once."]
---

Dispatch **Run evaluation** only on explicit request. From `main` or your PR branch you can score an available image independently of CI and E2E. Choose your PR branch and its current preview for [independent reranking jobs]({{ '/Evaluation/#decision-reranking-on-the-same-shortlist' | relative_url }}). Each dataset gets a single-call job with Decision-assessed hopping and an ordinary multi-turn job with server hopping off. Other live selections share the initial Recall. Fixtures use synthetic inputs.
