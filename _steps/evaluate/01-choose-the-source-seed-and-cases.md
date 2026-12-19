---
workflow: "evaluate"
order: 1
anchor: "choose-the-source-seed-and-cases"
title: "Choose the source, seed, and cases"
chapter: "Prepare"
figure: "Run a public QA evaluation"
caption: "The production image, seed digest, and locked questions identify the run."
guide: "/Evaluation/#image-boundary-and-tool-surface"
question: "Inspect this step"
details: ["Use a dated seed suffix to select a saved version. The workflow pins each selected seed before model work."]
---

For shared live scoring on `main`, choose a production or preview image and at least one public dataset. `latest` selects each dataset’s current verified seed. For a live evaluation from a validated owner PR, use its exact preview digest, **all five** locked datasets, and one explicitly verified dated `seed_version`; `latest` is rejected on this route. An image tagged for a PR does not switch a workflow on `main` into PR mode. For fresh corpus imports use the local Docker builder, not a live scoring job.
