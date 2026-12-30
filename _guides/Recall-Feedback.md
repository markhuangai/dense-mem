---
title: "Recall feedback retirement"
permalink: "/Recall-Feedback/"
legacy_source: "Recall-Feedback.md"
workflows: ["feedback"]
---

# Recall feedback retirement

[Application change #1214](https://github.com/markhuangai/dense-mem/pull/1214) retired Recall ratings. Check authenticated `tools/list` on your installation to see which tools it offers. Update strict clients before deploying a release with this change.

## Flow

A search for the rehearsal location can return several passages. Use `recall_id` to correlate the response with the search. Use the `evidence_id` of the passage that names the room to [trace its source]({{ '/Technical-Reference/#trace_memory' | relative_url }}).

## Submission

Remove calls to `submit_recall_session_feedback` and stop expecting `suggested_actions` in [Recall results]({{ '/Technical-Reference/#recall_memory' | relative_url }}). Refresh tool discovery after upgrading. No follow-up submission is required.

## Partial Failure

Stop replaying queued ratings when the tool is retired. If a source lookup returns incomplete history, respect the reported omissions. Cite only the passages you can verify.

## Stored Investigation Record

The upgrade permanently removes eligible feedback, including unexpired queries, comments and ranking details. It retains historical ownership mappings and completed privacy receipts. Retiring feedback leaves the underlying Evidence in place.

## Offline Use And Retention

Verify an offline restore and stop writers before upgrading. Account for retained transfer copies and backups on both hosts. Resolve transfer copy holds and complete affected erasures and staging cleanup first.

Installers that include local team deletion automatically retire private legal holds, even when feedback exists. Earlier installers can require release before feedback removal. Transfer copy holds remain effective in either case.

When the upgrade includes both changes, the [OAuth issuer transition]({{ '/Operations-Runbook/#mcp-oauth-connections' | relative_url }}) commits first. If feedback removal fails, that transition remains in effect. Resolve the reported blocker and resume from the verified checkpoint. Follow the [migration guide](https://github.com/markhuangai/dense-mem/blob/main/migrations/postgres/README.md#recall-feedback-clearance) for your target version.
