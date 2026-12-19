---
workflow: "evaluate"
order: 2
anchor: "run-matched-cases-on-github-hosted-runners"
title: "Run scoring on GitHub-hosted runners"
chapter: "Execute"
figure: "Run a public QA evaluation"
caption: "Main and fixtures share the initial search. An authorized live PR gives each reader its own job."
guide: "/Evaluation/#matched-campaign-and-comparison"
question: "Inspect this step"
details: ["The shared route defaults to four workers. A live owner PR requires six workers per job and can run up to three jobs at once."]
---

Dispatch **Run evaluation** only on explicit request. On the [current PR route]({{ '/Evaluation/#decision-reranking-on-the-same-shortlist' | relative_url }}), select your fully validated PR branch and exact preview; there is no trial selector. Each dataset gets one single-call job with Decision-assessed hopping and one ordinary multi-turn job with server hopping off. Both rerank eligible searches. Each queued job rechecks its authorized source, image and CI/E2E receipts before provider work. A fixture run is not live evidence.
