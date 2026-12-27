# Topics and Community placement

Team managers inspect Topics and their publication history in the team portal.
Saving requires the write grant. Cookie-authenticated writes require the portal
CSRF token. MCP remains the external memory contract.

Select a Topic or create a definition. Change its label, description, aliases,
or optional parent. Add the changes, enter a reason, and select **Save**. The
portal sends a bounded edit list to `POST /ui/api/topics/edits` with an operation
key and each record's current edit version. An active parent can be outside
the catalog page. The server checks the versions, parent scope, and hierarchy
before saving the revisions, history, audit and replay in one transaction.

A version conflict returns 409. Refresh the record, review the current values,
and apply the changes again. An unchanged operation-key retry returns the
committed result. A changed body needs a new key. The original owner can read
older drafts in History. After authorization, the legacy write routes replay
already committed requests and return 410 for new commands.

## Topic assignment and Community placement

Remember publishes validated direct memberships in its Evidence transaction.
An independent assignment can commit while another Evidence write is running.
Automatic placement uses the version of the child and optional parent. The
parent contributes to browsing without expanding Recall. A Topic filter selects
the union of direct, eligible memberships. Private Evidence is ineligible for
shared organization.

Pausing maintenance stops background work while foreground assignment continues.
Changing organization to disabled takes effect at the next settings read.

## Operator diagnosis and upgrade

In Memory housekeeping, open the relevant failure count to inspect the
current work and its last verified run. Correct the cause before retrying
that run. A retry defaults to one batch and can incur provider charges.
Uncategorized Evidence remains searchable. Use explicit reassessment for
up to 20 eligible shared items from one team. Current window usage covers
the active schedule. Recorded model usage is cumulative and vector calls
appear under each run.

At TRACE, protected stdout records manager outcomes and diagnostic payload
chunks. Join the correlation, operation, team and profile IDs, check the chunk
count, and verify the digest before reading the captured values. A stale Save
records the expected and observed version. Authorization rejection records the
outcome without the request body.

Stop all application services and verify a restorable backup before upgrading.
Follow the [offline upgrade procedure](../../adr/architecture.md#offline-upgrades)
to reach the v2.9.9 checkpoint before starting v3 on a populated v2 database.
Databases older than v2.8.0 must complete the released v2.8.0 upgrade first.
Use the pinned v2.9.9 installer to finish any pending relational Topic copy.
It resumes from persisted batches and verifies identities, counts and
fingerprints before releasing the write fence.

Fresh v3 installations create the schema directly. Recover from backup only
before reopening writes. Use forward repair once the application accepts writes.
