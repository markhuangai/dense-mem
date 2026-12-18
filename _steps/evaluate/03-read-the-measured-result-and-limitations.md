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

Read each job artifact and the aggregate. For `hop`, compare the first search
with the Evidence actually returned, then read single-call and ordinary
multi-turn answers separately. Report any incompatible comparison as
unavailable. Keep exact DEBUG diagnostics in the private capture. Only a newer
verified shared-search result with `full_public_campaign=true` can replace the
overall baseline. Split and hop results stay separate.
