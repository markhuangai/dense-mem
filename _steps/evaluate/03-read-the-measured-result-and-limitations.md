---
workflow: "evaluate"
order: 3
anchor: "read-the-measured-result-and-limitations"
title: "Read the measured result and limitations"
chapter: "Review"
figure: "Run a public QA evaluation"
caption: "The aggregate includes every selected dataset and the scores it produced."
guide: "/Evaluation/#trace-a-slow-or-failed-question"
question: "Inspect this step"
details: ["Verify the answer counts, shared initial inputs, capture, cleanup and transfer for each dataset."]
---

Read each dataset report and the aggregate. For a smoke run, check `evaluation-smoke-comparison` for ten completed answers per selected pack and matching seed digests. Keep that sample separate from the full 1,000 answers per dataset. Check [initial Recall timing and support]({{ '/Evaluation/#read-one-initial-recall' | relative_url }}) once per assigned question. Both numeric artifacts request 90 days. Verify actual expiry before saving the study evidence. The two hop rows measure extra lookups inside the shared first Recall. Verify the reader count and effective hop setting. Check how many attempts yielded measurements. A measured miss earns zero. If scoring stops, committed initial observations and answer scores can be recovered and the job stays incomplete. Keep missing results visible and compare saved reports in a separate analysis session.
