---
title: "Recall feedback retirement"
permalink: "/Recall-Feedback/"
legacy_source: "Recall-Feedback.md"
---

# Recall Feedback

Current source retires `submit_recall_session_feedback`, the Control feedback page, its settings and the feedback metrics. Check the tools advertised by your deployed server with `tools/list`. Older releases may still offer the tool.

## Before upgrading

Remove feedback submissions and any requirement for `suggested_actions` from clients. Recall still returns `recall_id` for correlation. Use `evidence_id` for [trace requests]({{ '/Technical-Reference/#trace_memory' | relative_url }}).

Migration `20261229032116` permanently removes eligible feedback history, including unexpired records. Audit log retention cannot postpone this deletion.

If the target image includes `20261231135819`, follow the [local clearance procedure]({{ '/Operations-Runbook/#destructive-migration-boundary' | relative_url }}). Private legal holds and transfer copy holds retire automatically. Review [queued erasures and retention dates]({{ '/Operations-Runbook/#v3-database-entry' | relative_url }}) before upgrading. For earlier images, follow the release’s own migration guide.
