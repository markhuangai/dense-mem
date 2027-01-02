---
workflow: "evidence"
order: 15
anchor: "ask-about-exceptions"
legacy: "step-15"
title: "Ask about exceptions"
chapter: "Follow up"
figure: "A second search"
scene: "ask"
fallback: "A search for legal holds finds E3."
caption: "The assistant excludes E1 because it already has the retention rule."
question: "Does an exclusion replace the query?"
details: ["Each new call requires a query. The server checks the caller’s current access before returning any passage."]
refs: ["internal/recall/recall.go:101"]
guide: "/Technical-Reference/#recall_memory"
---

The assistant searches for exceptions to routine expiry.

```json
{
  "query": "Do legal holds suspend snapshot expiry?",
  "known_evidence_ids": ["{{ site.data.examples.atlas.evidence.E1.id }}"]
}
```

E3 states that legal holds suspend expiry. The assistant can now explain both the general rule and the exception.
