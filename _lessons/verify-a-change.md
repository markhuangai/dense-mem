---
slug: "verify-a-change"
area: "operations"
order: 5
title: "Verify and publish a change"
summary: "Follow changes through source checks and the published site."
references: [["Development and testing", "/Development-And-Testing/"], ["Documentation maintenance", "/Documentation-Maintenance/"]]
covers: ["ops:develop", "ops:test", "ops:ci", "ops:release", "ops:docs"]
frames:
  - id: verify
    title: "Check the changed behavior"
    behavior: "A contributor runs the checks that exercise their change."
    mechanics: "Application changes use the relevant source tests and CI. Documentation changes check structured source, examples, and the pinned application contracts."
    story:
      - ["change", "Contributor", "Change a Dense-Mem example", ""]
      - ["check", "Checks", "Verify the resulting behavior", "result"]
    flow:
      - ["change", "Candidate revision", "Run focused checks", ""]
      - ["check", "Documentation source", "Verify references and examples", "gate"]
    fields: ["pages-revision"]
  - id: publish
    title: "Check the published page"
    behavior: "After merge, the contributor opens the published example and its bookmark."
    mechanics: "The content service syncs docs-source. Check the merged commit in the sync receipt and load the affected public links."
    story:
      - ["change", "Documentation source", "Merged revision", ""]
      - ["check", "Published site", "Open the rendered lesson", "result"]
    flow:
      - ["change", "docs-source commit", "Sync the source", ""]
      - ["check", "Public URL", "Verify the same revision and deep links", "result"]
    fields: ["pages-revision"]
---
