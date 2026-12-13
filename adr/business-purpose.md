# Business purpose

What should a person or team gain by connecting an AI client to Dense-Mem?

- Status: Accepted

## Decision

Help people carry knowledge across conversations, tools and model providers
under their own control. Give each authorized client the context to understand
earlier decisions, judge whether the same constraints still apply and build on
what the team learned.

**How does this feature help a future authorized client use accumulated
knowledge?** Ask that question when deciding what belongs in Dense-Mem.

## Rationale

A repository can show that a service uses PostgreSQL. It rarely explains
which constraint ruled out a second database. That reason may be the most
useful thing to recover months later, when a different client is asked to
revisit the choice.

“We chose PostgreSQL” is valid Evidence on its own. “We chose PostgreSQL
because the team already operates it and needs transactional writes” gives a
later client a way to evaluate the choice. If the team changes, the client
can check the assumption about operational experience. Code details are
worth preserving when they explain a constraint, trade-off or outcome.

## Client and service responsibilities

**Connected clients** decide when memory is useful, what to submit and how
to interpret what they retrieve. They investigate unanswered questions and
can contribute an explanation when they have a source for it. A client is
free to leave a question unanswered.

**Dense-Mem** preserves [exact Evidence and its history](domain-model.md#evidence-and-occurrences),
controls access and helps clients find relevant material. It can assess
submissions, maintain search indexes and organize existing Evidence even
between client sessions. It never initiates external research to fill a
knowledge gap. Calling a configured provider to process authorized input
does not give that provider authority to supply a missing reason.

## When a reason is missing

Preserve what the client actually supplied. A decision needs neither a
justification nor a type label to be useful. Turning a plausible explanation
into the team's recorded rationale would give future clients a reason to
trust something nobody said.

[Feedback on missing context](https://github.com/markhuangai/dense-mem/issues/1011)
and [questions for connected clients](https://github.com/markhuangai/dense-mem/issues/1012)
are investigations. Either would require a separate decision about what to
surface, to whom and how to avoid encouraging guesses. Neither is part of
the current [MCP contract](architecture.md#mcp-contract).
