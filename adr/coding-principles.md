# Coding principles

Where should a change live, and how much code does it need?

- Status: Accepted

## Decision

Give each rule one authoritative owner. Choose the smallest implementation
that preserves the supported behavior, its failure modes and the
[architecture boundaries](architecture.md#capability-boundaries). Judge the
design by following real callers through the decision to its consequences.

## Rationale

A dependency check can show which package a handler imports. It cannot tell
whether the handler has copied a permission check that will drift when a new
kind of credential arrives. The former capability inventory and dependency
checker also required edits for unrelated structural changes. Keep ownership
visible in the code, in its tests and in review.

## One owner for each decision

Trace the authoritative value, default, validation, state transition or error
classification before editing a consumer. Keep use-case policy with its
capability and shared pure policy in the narrowest suitable domain package.
Expose a small public contract or a port defined by its consumer. Split
responsibilities when independent reasons to change force unrelated edits
or tests to move together.

For example, a team reader may write to their own private space. An MCP
handler that requires a team write grant for every submission would block
that valid request. The handler validates the requested shape. The service
uses [destination-aware policy](../internal/domain/memory_space.go) with
authenticated grants, and the write must still be authorized at commit.

Prefer fixing the rule at its owner. A downstream guard needs a concrete
reason, such as preserving another caller's valid behavior or keeping two
distinct policies separate. Keep one live implementation after callers have
moved and retire forwarding layers once their purpose ends.

## Simplest sufficient design

1. Identify the supported case that fails and the smallest change that
   restores it. Consider removing obsolete work or reusing an existing owner.
2. Check the standard library and installed dependencies. For a remaining
   gap, prefer a maintained package when its documented API, compatibility,
   license, security and maintenance cost fit the project. Explain the reason
   for custom logic when they do not.
3. Require a concrete need for an interface, wrapper, setting, worker or
   durable state. Similar syntax alone is a poor reason to combine policies
   that can change independently.

## Failures and review

Translate infrastructure errors at the adapter boundary. Give required
failures a typed, actionable result. Make optional degradation visible and
propagate cancellation. A failed read presented as an empty list can send
a client looking for evidence it already has.

Before recommending a change in review, name the affected caller, the changed
decision, a reachable failure or cost and a simpler compatible remedy. Check
the counterexample against the [accepted scope and review rules](../AGENTS.md#code-review-rules).
Use [real behavior checks](testing-principles.md#choose-the-proof) to show
that a fix preserves the other supported paths. If it needs a different
approved contract, revisit the decision with the maintainer first.
