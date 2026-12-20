---
workflow: "evidence"
order: 14
anchor: "return-evidence"
legacy: "step-14"
title: "Return the passage and a topic hint"
chapter: "Recall"
figure: "The first recall result"
scene: "return"
fallback: "Recall returns the exact rule and hints at its retention topic."
caption: "Two eligible direct members belong to the hinted topic. One of them is the E1 just returned."
question: "What else can be in the result?"
details: ["A current, eligible equivalence group can produce one representative and bounded alternate IDs. Recall can also attach conflict positions with exact quotes, search state, and explicit degradations. Long historical contexts and bounded alternate lists can report truncation.","Topic hints come from the returned Evidence and its visible equivalents. Recall ranks topics by overlap with these hits, then by additional eligible Evidence. It reports truncation when the topic limit cuts the list."]
source_revision: "b30fd852a62f24b3da3926103a0b13f11d23b7b5"
refs: ["internal/recall/postgres/recall_repository.go:139", "internal/recall/recall_organization.go:125", "internal/recall/postgres/recall_organization.go:239", "internal/recall/recall.go:230", "internal/recall/hop.go:23", "internal/tools/registry/uat_feedback.go:37"]
guide: "/Recall-Ranking/"
sequences: ["database_read"]
---

Recall loads the actual records and checks their visibility and lifecycle again. With limit 1, the caller gets E1’s exact passage, its Evidence ID, and its shared-space label.

The winning passage is a direct member of the hinted retention topic. The example includes the winner and the legal-hold passage in its eligible count because the request supplied no known IDs.

A limit of one also skips
[optional multi-hop assessment]({{ '/Recall-Ranking/#optional-evidence-led-multi-hop' | relative_url }}).
The example does not make a targeted follow-up search. Conflicts and related Topics refer to the final returned selection. If Recall feedback is enabled and a snapshot is captured, it records that same selection, not a second comparison ranking.
