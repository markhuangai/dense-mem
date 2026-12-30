---
slug: "give-feedback"
area: "assistants"
order: 5
title: "Check the source of an answer"
summary: "Use the Recall ID to identify a search and the Evidence ID to trace the passage Sam relied on."
references: [["Cite a result", "/Using-Dense-Mem/#cite-a-selected-result"], ["Recall feedback retirement", "/Recall-Feedback/"]]
covers: ["recall_memory", "trace_memory"]
frames:
  - id: observe
    title: "Identify the search"
    behavior: "Sam asks where the rehearsal takes place. The assistant finds Maya’s note."
    mechanics: "The host can use recall_id to identify this call. All passages returned by the call share that context."
    story:
      - ["room", "Saved words", "$room", ""]
      - ["answer", "Answer", "$answer", "result"]
    flow:
      - ["room", "Recall result", "$room", ""]
      - ["event", "Search identifier", "recall_id", "gate"]
    fields: ["recall-request-id", "selected-quote"]
  - id: record
    title: "Verify the passage"
    behavior: "Sam wants to know where the room information came from."
    mechanics: "Copy the selected result’s evidence_id into trace_memory. Trace checks current access before returning the source and any omissions."
    story:
      - ["answer", "Claim to check", "$answer", ""]
      - ["room", "Source passage", "$room", "result"]
    flow:
      - ["room", "Selected result", "evidence_id", ""]
      - ["trace", "Trace", "Authorized source history", "result"]
    fields: ["recall-id", "trace-id"]
tools: ["recall_memory", "trace_memory"]
---
