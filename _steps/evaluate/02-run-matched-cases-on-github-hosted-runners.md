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

For each explicitly authorized run or retry, start a fresh **Run evaluation** dispatch. Both actors must be administrators. Select the workflow from `main` or your own open, non-draft PR branch in the same repository targeting `main`. Select the runtime image separately. Choose at least one live dataset. All five start selected.

Choose one [Recall setup]({{ '/Evaluation/#choose-one-recall-setup' | relative_url }}) and check `server_settings` in the scoring log. Keep `reader_mode=single` with `multi_hop=true`. To score both readers from one shared initial Recall, set `multi_hop=false` and `reader_mode=single+multiple`. Turning off reranking alone still allows Decision hop assessment.

If a live preflight was requested, set `smoke=true` with one reader, configured Decisions and multi-hop enabled. Each selected job verifies the complete [heading coverage]({{ '/Evaluation/#heading-coverage' | relative_url }}) and scores the first ten questions. Keep `smoke` off for a full run.
