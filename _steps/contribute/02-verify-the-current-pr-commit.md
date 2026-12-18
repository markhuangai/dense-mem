---
workflow: "contribute"
order: 2
anchor: "verify-the-current-pr-commit"
title: "Verify the current PR commit"
chapter: "Review"
figure: "Deliver and validate a product change"
caption: "Reviewer outcomes and required checks refer to the exact PR commit."
guide: "/Development-And-Testing/#review-and-ci-phases"
question: "Inspect this step"
details: ["A new commit needs current-head evidence. Record review resolutions and the source identity alongside the resulting GitHub runs."]
---

Use the documented review phase and full validation gate. Confirm the selected
scenarios, production image and required final statuses for the PR head. When a
plan sends PostgreSQL or production-entry checks to CI, verify the named case
passes, subcases and cleanup on that source. A skipped or missing case does not
count, even when the workflow is green.
