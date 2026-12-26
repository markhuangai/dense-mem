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

Dispatch **Run evaluation** only on explicit request. From `main` or your PR branch, select a preview, prerelease or release image. Each dataset gets one job. Keep `reader_mode` at `single` for one answer per question. Set `multi_hop` to false before choosing `single+multiple` to score both answers from the same initial Recall. CI and E2E run separately.

For live scoring, use an image with OpenAI Decisions and multi-hop Recall support. Check `server_settings` in the scoring log. The `multi_hop` input defaults to true and requires `single` for live runs. Set it to false to disable extra server lookups on the disposable server. Choose one [Recall setup]({{ '/Evaluation/#evaluation' | relative_url }}). The default honors saved reranking. Use `absent` for hybrid retrieval with optional generative hops or `configured` to require Decision reranking. Every retry requires separate authorization.

If a live preflight was requested, set `smoke=true` with one reader, configured Decisions and multi-hop enabled. Each selected job verifies the complete [heading coverage]({{ '/Evaluation/#heading-coverage' | relative_url }}) and scores the first ten questions. Keep `smoke` off for a full run.
