# ADR 0025: Retire Memory Pack Export and the MCP Export Prompt

- Status: Accepted
- Date: 2026-11-30
- Refines: ADR 0001, ADR 0017
- Maintainer approval: [issue #886](https://github.com/markhuangai/dense-mem/issues/886)

## Decision

Memory packs are retired. The public MCP contract no longer offers
`export_memory_pack`, and the `dense-mem.memory-pack.v3.0` artifact is no
longer produced. Pack import was removed earlier. A call to the removed tool is
rejected like any unknown tool, with JSON-RPC `-32601` and the bounded
`tool_not_available` reason. There is no deprecation period or stub.

`trace_memory` remains the way to read Evidence provenance. It returns the
exact Evidence, occurrences, source revisions, decisions, lifecycle and
explicit omissions for one authorized Evidence ID per call. The single hashed
artifact and the batch read are not replaced.

The MCP prompt `export_memory_as_agent_skill` is retired with packs. It was the
prompt catalog's only entry, so the catalog and the MCP prompt registration are
removed rather than kept empty. The server advertises no `prompts` capability,
`prompts/list` returns an empty list, and `prompts/get` for the removed name
returns `-32602`.

The contract version stays `dense-mem.v2.8.0`. The version identifies the
terminal Remember shape and replay semantics, not the set of tools; the Remember
request hash embeds it, so changing it would reject unchanged same-key retries.
`tools/list` remains the authority for which tools a server offers.

Lookup failures stay content-free: logs identify the team, profile, credential
and correlation ID of the caller, not the requested tool name.

## Risk and verification

- Hosts that cached the tool list, call the tool from scripts, or show the
  prompt as a command fail after an upgrade. The rejection is actionable and
  pinned by tool-list and call-rejection tests on every public surface; the
  documentation names `trace_memory` for provenance reads.
- Deleting export assertions can drop coverage of invariants that outlive
  packs. Isolation, exact content, alias resolution, source revisions and event
  budgets are asserted through `trace_memory` before the export assertions are
  removed.
- A runner and a server built on opposite sides of this change disagree about
  the tool set. Evaluation pairs the runner and image by revision.
