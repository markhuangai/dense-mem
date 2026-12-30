---
title: "Recall feedback retirement"
permalink: "/Recall-Feedback/"
legacy_source: "Recall-Feedback.md"
---

# Recall Feedback

Current source retires `submit_recall_session_feedback`, the Control feedback page, its settings and the feedback metrics. Check the tools advertised by your deployed server with `tools/list`. Older releases may still offer the tool.

## Before upgrading

Remove feedback submissions and any requirement for `suggested_actions` from clients. Recall still returns `recall_id` for correlation. Use `evidence_id` for [trace requests]({{ '/Technical-Reference/#trace_memory' | relative_url }}).

Migration `20261229032116` permanently removes eligible feedback history, including unexpired records. Audit log retention cannot postpone this deletion. Follow the [upgrade procedure]({{ '/Operations-Runbook/#destructive-migration-boundary' | relative_url }}) on both transfer peers before starting either installer.

In builds with the local team deletion migration, private legal holds retire automatically and do not prevent feedback removal. Transfer copy holds still apply.
