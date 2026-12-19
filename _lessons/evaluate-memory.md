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
    mechanics: "Main and fixtures share the initial Recall. Live evaluation on a validated owner PR runs independent jobs: single-call uses Decision-assessed hopping; ordinary multi-turn has server hopping off. Both rerank eligible groups. Compare the order of the same groups on the first lookup, final returned Evidence, and answers separately. Paired answer outcomes require matching complete first inputs of the same policy-neutral version; later tool use can still differ."
    story:
      - ["question", "Example question", "$question", ""]
      - ["room", "Expected source", "$room", ""]
      - ["result", "Dataset report", "Recall and answer scores", "result"]
    flow:
      - ["question", "Locked question", "Run authenticated Recall", ""]
      - ["room", "Expected source mapping", "Score retrieved support", "gate"]
      - ["result", "Dataset report", "Record score and completion", "result"]
    fields: ["eval-result", "recall-id"]
sources: [["Manual evaluation selection", ".github/scripts/evaluation-dispatch.cjs#L123-L159"], ["Public evaluation workflow", ".github/workflows/evaluation.yml#L293-L310"], ["Same-shortlist and final source scoring", "cmd/eval-runner/rerank_replay.go"], ["Evaluation guide", "tests/eval/README.md"]]
---
