---
workflow: "evaluate"
order: 3
anchor: "read-the-measured-result-and-limitations"
title: "Read the measured result and limitations"
chapter: "Review"
figure: "Run a public QA evaluation"
caption: "The aggregate includes every selected dataset and the scores it produced."
guide: "/Evaluation/#change-gate-and-artifacts"
question: "Inspect this step"
details: ["Verify 1,000 locked answers per reader and dataset plus restore, capture, cleanup and transfer. An independent trial requires all ten distinct jobs and their cleanup, not just a matching total."]
---

Read each job artifact and the aggregate. For the reranking route, compare the first lookup’s two orders of the same authorized shortlist, then examine the final returned ten and the actual reader answers separately. A gain on the first ten does not prove a better answer. Distinguish a source outside the candidate pool from one that was retrieved but ranked lower. Report unavailable comparisons and missing cells against the full denominator; publish numeric evidence only. Older split and generation-hop results are separate policies. Only a newer verified shared-search result with `full_public_campaign=true` can replace the overall baseline.
