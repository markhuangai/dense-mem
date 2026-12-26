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

Enter a tag for a Dense-Mem preview, prerelease or stable release. The workflow resolves the image once and records its digest. Shared scoring uses each selected dataset’s latest verified seed by default. You can specify a dated version to reproduce a run. With a heading-capable image, select a [prepared seed]({{ '/Evaluation/#heading-coverage' | relative_url }}). When testing a new backfill, use the common dated suffix before promoting the aliases.
