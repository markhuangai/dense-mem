---
slug: "evaluate-memory"
area: "operations"
order: 4
title: "Check whether search helped"
summary: "Give the system known questions and measure whether the returned sources support the answers."
references: [["Public evaluation", "/Evaluation/"], ["Development and testing", "/Development-And-Testing/"]]
covers: ["ops:evaluation", "profile:evaluation", "ops:seed-building"]
frames:
  - id: prepare
    title: "Start with the same inputs"
    behavior: "The evaluator chooses a saved set of questions and source notes."
    mechanics: "The GitHub-hosted workflow pins the production image and selected PostgreSQL seeds. Each seed boots in fresh writable storage with Topic organization disabled."
    story:
      - ["dataset", "Prepared questions", "Known source notes", ""]
      - ["run", "Evaluation", "Pinned inputs", "result"]
    flow:
      - ["dataset", "Selected dataset", "Resolve seed digest", ""]
      - ["run", "Hosted runner", "Restore fresh database", "gate"]
      - ["server", "Production server image", "Authenticated Recall and Trace", ""]
    fields: ["eval-runner"]
  - id: score
    title: "Compare results to the sources"
    behavior: "The report shows how often search surfaced a useful source."
    mechanics: "Single-call and multi-turn readers share the initial Recall by default. In a split trial, each reader searches independently. Compare reader behavior only where the complete policy-neutral first inputs match."
    story:
      - ["question", "Example question", "$question", ""]
      - ["room", "Expected source", "$room", ""]
      - ["result", "Dataset report", "Recall and answer scores", "result"]
    flow:
      - ["question", "Locked question", "Run authenticated Recall", ""]
      - ["room", "Expected source mapping", "Score retrieved support", "gate"]
      - ["result", "Dataset report", "Record score and completion", "result"]
    fields: ["eval-result", "recall-id"]
sources: [["PR evaluation selection", ".github/workflows/production-image-e2e.yml"], ["Public evaluation workflow", ".github/workflows/evaluation.yml"], ["Source scoring", "internal/evalharness/report.go"], ["Evaluation guide", "tests/eval/README.md"]]
---
