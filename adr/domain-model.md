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
history. No operation may reactivate a revoked identity.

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
dependent memory and fence stale retries and jobs. A transfer copy hold blocks purge of the protected copy.
Private-memory legal holds are retired. Following lineage for erasure grants no ordinary
access to another private space. Ambiguous legacy attribution stays sealed.

### Local team deletion

Only Control administrators may permanently delete a team. Remove local
shared memory, Topic history and assignments, every credential and each
credential's private space before reporting success. The credential owns
its notes even when an SSO user created it. Follow original writers through
supporting copies. Preserve independent human notes and detach references
to removed data. Keep only the inaccessible, scrubbed team and memberships
required by surviving SSO spaces. Release the team name and forbid ID reuse.

A team manager cannot authorize destruction of another writer's notes.
Reject active directory provisioning, unfinished handoffs and affected local
copy holds or frozen decisions. A hold protecting only surviving SSO notes
does not block removal. Erase uncertain legacy records. Keep a sealed record
only when verified sources prove human authorship. If it also contains
inseparable key text, count the exception once and keep only indispensable
support. Record removed links separately so surviving notes remain valid.
An offline peer has no say in local deletion. A local result makes no claim
about another installation. Independent erasure still requires the usual
two-host review where applicable.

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
