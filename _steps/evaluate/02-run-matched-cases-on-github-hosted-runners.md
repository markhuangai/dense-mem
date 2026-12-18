---
workflow: "evaluate"
order: 2
anchor: "run-matched-cases-on-github-hosted-runners"
title: "Run scoring on GitHub-hosted runners"
chapter: "Execute"
figure: "Run a public QA evaluation"
caption: "By default, both readers share the initial search. Split and hop jobs search independently."
guide: "/Evaluation/#matched-campaign-and-comparison"
question: "Inspect this step"
details: ["The default route accepts 4 to 10 workers. Either independent trial uses six workers per job, with up to three jobs at once."]
---

Only dispatch **Run evaluation** on explicit request. For shared search,
select `main` or your PR branch with its published preview. For either a live
[split trial]({{ '/Evaluation/#independent-reader-jobs' | relative_url }}) or
[hop trial]({{ '/Evaluation/#evidence-led-hop-trial' | relative_url }}), select
your own fully validated PR branch and its exact preview. Omit the trial for
fixtures. Verify the pinned source, image and seed in each result.
