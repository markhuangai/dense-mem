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

For ordinary scoring, choose a production image and at least one public dataset. Leave `seed_version` at `latest` for each dataset’s current verified seed. An authorized `split` or `hop` trial instead requires all five datasets and one verified dated suffix. Once the stable refresh workflow is on main, successful stable releases migrate the existing seeds automatically. Use the local Docker builder for a fresh import.
