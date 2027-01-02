---
workflow: "evidence"
order: 14
anchor: "return-evidence"
legacy: "step-14"
title: "Return the passage"
chapter: "Recall"
figure: "The first recall result"
scene: "return"
fallback: "Recall returns the exact rule."
caption: "The first result is E1, the routine retention rule."
question: "What else can be in the result?"
details: ["A current, eligible equivalence group can produce one representative and bounded alternate IDs. Recall can also attach conflict positions with exact quotes, search state, and explicit degradations. Long historical contexts and bounded alternate lists can report truncation."]
refs: ["internal/recall/recall.go:182", "internal/recall/hop.go:23"]
guide: "/Recall-Ranking/"
sequences: ["database_read"]
---

Recall loads the actual records and checks their visibility and lifecycle again. With limit 1, the caller gets E1’s exact passage, its Evidence ID, and its shared-space label.

A limit of one also skips
[optional multi-hop assessment]({{ '/Recall-Ranking/#optional-evidence-led-multi-hop' | relative_url }}).
The assistant can still make another call.
