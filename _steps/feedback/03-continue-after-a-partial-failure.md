---
workflow: "feedback"
order: 3
anchor: "continue-after-a-partial-failure"
title: "Continue after a partial failure"
chapter: "Recover"
figure: "Record recall feedback"
caption: "A bounded partial result identifies the entries needing attention."
guide: "/Recall-Feedback/#partial-failure"
question: "Inspect this step"
details: ["Retain successful entries and do not infer that later observations were stored when the result says otherwise."]
---

Inspect recorded_count and failed_index. Entries before the failed index were recorded. Retry the failed and later entries only where the returned recovery information permits it.
