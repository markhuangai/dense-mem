---
workflow: "privacy"
order: 3
anchor: "verify-the-outcome-and-audit"
title: "Verify the outcome and audit"
chapter: "Confirm"
figure: "Erase an owner’s private memory"
caption: "The operation reports what was processed under its authorization."
guide: "/Data-Model-And-Storage/#isolation-and-private-erasure"
question: "What does completed mean?"
details: ["Match the operation ID to the private space you selected. A queued request confirms acceptance. A completed request confirms the purge on this installation.", "If another installation holds a copy, request erasure there separately. Check backups under their own retention policy."]
---

Poll the operation ID until the status is `completed` or `failed`. If it fails, give the operator the ID to check the audit history and failure reason.
