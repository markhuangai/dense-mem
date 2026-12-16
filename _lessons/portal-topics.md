---
slug: "portal-topics"
area: "user-portal"
order: 4
title: "Organize a team’s notes"
summary: "Save a Topic definition in the User Portal and see what a bandmate can find."
references: [["Topics and organization", "/Topics-And-Organization/"]]
covers: ["ui:topics", "ui:topics-save", "topic-follow-up"]
frames:
  - id: draft
    title: "Edit a Topic"
    behavior: "The manager adds a description to Rehearsals so the band can recognize it."
    mechanics: "Open a topic in the editor drawer and add the change to the queue. Each queued edit keeps the selected record version."
    story:
      - ["topic", "Current Topic", "$topic", ""]
      - ["topic", "Edited Topic", "$topic", "gate"]
    flow:
      - ["topic", "Current definition", "$topic", ""]
      - ["topic", "Topic edit", "Proposed description", "gate"]
    fields: ["topic-edit-version", "role"]
  - id: preview
    title: "Save and verify"
    behavior: "The manager enters the reason and selects Save."
    mechanics: "Select Review changes, verify the team and edits, enter an audit reason and save. The server checks versions and commits the catalog change and audit together. The scheduler revisits affected memberships."
    story:
      - ["topic", "Save", "Rehearsals with a description", ""]
      - ["topic", "Saved", "$topic", "result"]
    flow:
      - ["topic", "Expected version", "Check each Topic version", "gate"]
      - ["topic", "Current catalog", "Updated Topic definition", "result"]
    fields: ["topic-edit-version", "topic-id"]
  - id: follow
    title: "Follow the topic"
    behavior: "After assignment becomes current, Sam opens Rehearsals and finds Maya’s note."
    mechanics: "Recall fetches eligible direct members of the selected Topic."
    story:
      - ["topic", "Related topic", "$topic", ""]
      - ["room", "In Rehearsals", "$room", "result"]
    flow:
      - ["topic", "Selected topic ID", "$topic", ""]
      - ["room", "Authorized direct member", "$room", "result"]
    fields: ["topic-filter", "topic-id"]
sources: [["User Portal Topic editor", "web/src/user/TopicsPanel.tsx#L215"], ["Topic Save handler", "internal/http/user_portal_topic_management.go#L213"]]
---
