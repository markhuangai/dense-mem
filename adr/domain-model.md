# Domain model

What counts as memory, who controls it and what can change over time?

- Status: Accepted

## Decision

Exact Evidence is canonical memory. Keep the submitted words, every occurrence,
source revision, authorship, provenance, conflicts and lifecycle. Apply access
and ownership rules to each operation. Equivalence is derived from Evidence.

## Rationale

Two people can submit the same words for different reasons. Sharing a canonical
passage can reduce repetition in Recall, but merging their authorship would
make it impossible to explain where the words came from or who can correct
them.

## Evidence and occurrences

An **occurrence** records a particular submission. Retain the original item
and ordered spans so a reader can recover the exact text even after semantic
partitioning. Reusing equivalent Evidence preserves occurrence identity,
original wording, source revision, attribution and scope. A copy made during
migration does not count as independent corroboration.

A client may interpret a passage as a decision, rationale or lesson. Those
interpretations impose no required record types. Dense-Mem does not turn
retrieved context or provider output into submitted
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
| Team-managed API key | Its own space only | Current key grants apply, independent of the issuer |
| Personal API key | Its own space for writes. Employee may also allow reads of their notes in this team | Read only, even when the employee is a manager |
| Signed-in SSO member | That user's space for that team | Current team grants apply |
| MCP OAuth client | The space of its grant's backing credential or SSO membership | Grant scopes intersect current access |

Members and managers issue personal keys in **My credentials**. Managers
issue keys for jobs or contractors in **Team**. Control issues team-managed
keys. The issuing route fixes the class. Only the verified owner may rotate
a personal key or change its SSO read permission. All existing connections
follow that permission immediately. Deleting a key retires only its own space.

Rotation preserves the credential's identity and space, signs out its
browser sessions and invalidates its OAuth connections. Expiry preserves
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

Erasure covers recoverable local sources, session events, checkpoints
and supporting copies, including those made for another space during
migration. Invalidate dependent memory and fence stale retries and jobs.
Private legal holds and cross-installation copy holds are retired.
Following lineage for erasure grants no ordinary access to another
private space. Ambiguous legacy attribution stays sealed.

Each [installation](architecture.md#independent-installations) makes its
own privacy decisions. An erasure result covers only that installation.
A retained copy elsewhere requires its own local request.

### Leaving and rejoining a team

On confirmed loss of the last team entitlement, end the membership, disable
its personal keys and retire all their private spaces. Keep the person's
shared contributions and the team's jobs. A later return creates a new
membership and writer alias so the employee cannot edit earlier contributions.
A disabled mapping pauses access. Only an explicit deletion withdraws that
mapping permanently. Outages, suspensions, missing claims and ambiguous
historical denials cannot establish departure.

### Local team deletion

Only Control administrators may permanently delete a team. Remove all
local shared and private content, including employee notes, job keys,
equivalence groups and sealed migration copies. Keeping unreachable private
notes would contradict permanent removal of that team. Preserve the
non-content ownership and deletion receipts needed to verify history.
Release the name and prevent reuse of the old ID.

Reject active directory provisioning. Local deletion makes no claim about
another installation's data.

## Evidence equivalence

[Grouping](architecture.md#evidence-equivalence) is optional and applies only
to eligible, current team-shared Evidence. Two colleagues can independently
report the same decision. Recall can show one report and list the other in
`equivalent_evidence_ids`. Each author retains control of their own report.
Grouping creates no new Evidence, factual support or access rights.

Intake checks for duplicates independently. Disabling grouping leaves both
reports searchable and does not change intake or ownership rules.
