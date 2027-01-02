---
slug: "rehearsal-equivalence"
area: "workers"
order: 1
title: "When two notes say the same thing"
summary: "See how search can show one answer and retain both sources."
references: [["Evidence equivalence", "/Recall-Ranking/#evidence-equivalence"], ["Worker controls", "/Operations-Runbook/#evidence-equivalence"]]
covers: ["worker:evidence-equivalence", "control:maintenance"]
frames:
  - id: before-save
    title: "Check the worker"
    behavior: "Maya and Sam already have separate shared notes giving the same rehearsal room."
    mechanics: "Evidence equivalence defaults off. An operator enables it. Pausing stops new background work while search remains available."
    story:
      - ["room", "Maya’s note", "$room", "result"]
      - ["other", "Sam’s note", "Same room and date", ""]
    flow:
      - ["control", "Control Portal", "Enabled and unpaused", "gate"]
      - ["worker", "Compare shared Evidence", "Check meaning and context", ""]
    fields: ["sample-space", "equivalence-pending"]
  - id: search
    title: "Find the note"
    behavior: "Sam searches for the rehearsal room. One passage answers the question."
    mechanics: "If the pair qualifies, Recall can include the other Evidence ID on the result. Each note keeps its text, author and provenance. A different rehearsal date could change the answer and keep the notes separate."
    story:
      - ["room", "Search memory", "$room", "result"]
    flow:
      - ["worker", "Current group", "Two eligible notes", "gate"]
      - ["search", "Recall", "One passage and an alternate ID", "result"]
    fields: ["search-current", "recall-id"]
sources: [["Progress counts", "internal/equivalence/contract/maintenance.go#L173"], ["Compare shared passages", "internal/equivalence/equivalence_maintenance.go#L28"], ["Worker settings", "internal/domain/equivalence_maintenance.go#L6"], ["Recall", "internal/recall/retrieval.go"]]
---
