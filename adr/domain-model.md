# Domain model

What counts as memory, who controls it and what can change over time?

- Status: Accepted

## Decision

Exact Evidence is canonical memory. Keep the submitted words, every occurrence,
source revision, authorship, provenance, conflicts and lifecycle. Apply access
and ownership rules to each operation. Treat Topics, membership, hierarchy and
equivalence as derived organization.

## Rationale

Two people can submit the same words for different reasons. Sharing a canonical
passage can reduce repetition in Recall, but merging their authorship would
make it impossible to explain where the words came from or who can correct
them. Likewise, reorganizing a Topic must never change what a person said.

## Evidence and occurrences

An **occurrence** records a particular submission. Retain the original item
and ordered spans so a reader can recover the exact text even after semantic
partitioning. Reusing equivalent Evidence preserves occurrence identity,
original wording, source revision, attribution and scope. A copy made during
migration does not count as independent corroboration.

A client may interpret a passage as a decision, rationale or lesson. Those
interpretations impose no required record types. Dense-Mem does not turn
retrieved context, provider output or Topic definitions into submitted
Evidence. Factual Relationships, Entities, typed Values, predicates, graph
support and Dream are retired. [Intake](architecture.md#intake-and-publication)
preserves exact sources without reconstructing a factual graph.

## Destinations and ownership

One explicit `private` or `team_shared` destination applies to a whole
Remember submission. Authentication supplies the actual team, owner, space
and current generation. Never guess a destination or redirect a denied write.
External session identifiers supply provenance only.

| Caller | Private memory | Shared memory |
|---|---|---|
| Team API credential | Its own membership's space, including when issued by an SSO user | Current team grants apply |
| Signed-in SSO member | That user's space for that team | Current team grants apply |
| MCP OAuth client | The space of its grant's backing credential or SSO membership | Grant scopes intersect current access |

Rotation preserves the credential's identity and space. Expiry preserves
history for ordinary teams. A disposable demo trial has a separately
registered deadline. At expiry deny access, then revoke its identities
before removing its private and shared content. No operation may reactivate a revoked identity.

A team reader can write, correct, retract and erase their own private memory.
Shared mutations require current write permission and the applicable semantic
ownership. Reading a colleague's Evidence gives no right to supersede it,
resolve a conflict on their behalf or erase it. Preserve immutable authorship
when resolving ownership aliases.

## Lifecycle and privacy

A correction submits exact replacement Evidence with an authorized
supersession target. Append the decision and transition. Retraction ends
current eligibility while retaining lineage. Keep competing Evidence and
its conflict history, including which position was preferred and why.
Recheck visibility and authority when hydrating or mutating an old handle.

Retained history remains subject to privacy obligations. Erasure covers
recoverable sources, session events, checkpoints and supporting copies,
including copies made for another destination during migration. Invalidate
dependent memory and fence stale retries and jobs. A hold on any affected
copy blocks physical purge. Following lineage for erasure grants no ordinary
access to another private space. Ambiguous legacy attribution stays sealed.

Only the demo provisioner registers a new trial for automatic erasure.
An editable label cannot authorize disposal. Earlier trials require a
separately authorized selection. Defer the entire trial while any affected
copy is held or unresolved. Erase eligible trial content, including shared
Topic history, replay and diagnostics, in one transaction. Preserve the
content-free audit, ownership and upgrade records needed to verify the
installation. A restart must resume incomplete work without restoring access.

## Topics and equivalence

Each Topic has a stable ID and immutable revisions. Editing a definition or
restoring an earlier one appends a revision under the same ID. This keeps
past references meaningful as the team's vocabulary changes.

Only eligible, current team-shared Evidence enters shared organization.
A Topic can have many members and one item can belong to several Topics or
remain uncategorized. A filter selects the union of **current direct**
memberships. Selecting a parent alone does not include its children's members.

Community placement arranges Topics for browsing. Equivalence groups
interchangeable Evidence in context, independently of assignment. Sharing a
Topic establishes neither equivalence nor factual support. A change to the
hierarchy cannot expand authorization, create Evidence or transfer ownership.
[Publication rules](architecture.md#topic-publication) keep those derived
views current.
