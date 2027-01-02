---
workflow: "evidence"
order: 12
anchor: "find-candidates"
legacy: "step-12"
title: "Search by words and by meaning"
chapter: "Recall"
figure: "Two candidate lists"
scene: "channels"
fallback: "Full-text and vector branches produce their own ordered candidates."
caption: "The displayed vector order is illustrative. In a real call it depends on the embeddings and index."
question: "When does the server check access?"
details: ["Eligibility filters apply before candidate IDs leave storage. Recall checks access again when it loads the passages."]
refs: ["internal/recall/postgres/recall_repository.go:31"]
guide: "/Vector-Search-And-Ranking/"
sequences: ["ai_query_vector"]
---

PostgreSQL full-text search finds E1 because its search document contains both query terms. pgvector compares the query vector with eligible Evidence vectors, so passages with different wording can also surface.

Smaller cosine distance means a closer vector match. In this example E1 ranks first in both lists. E3 ranks second by vector similarity, and E2 trails it. Recall compares these positions next.
