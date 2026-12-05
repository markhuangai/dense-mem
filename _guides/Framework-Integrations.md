---
title: "Framework Integrations"
permalink: "/Framework-Integrations/"
legacy_source: "Framework-Integrations.md"
workflows: ["client","session"]
---

# Framework Integrations

The Python package provides a typed MCP core client, a Google ADK memory service, and a read-only LangChain retriever. Use a verified wheel built from the matching release source. Python 3.11–3.14 and MCP SDK `>=1.30.0,<2` are supported.

```bash
python -m pip install /path/to/densemem-VERSION-py3-none-any.whl
```

The core installs neither framework. Add `[adk]` or `[langchain]` to the wheel installation for the corresponding integration.

## Authentication And Operations

```python
from densemem import DenseMemClient

client = DenseMemClient(endpoint, token=api_key)
tools = await client.list_tools()
```

`endpoint` is the authenticated team MCP URL copied from the portal. Supply exactly one static `token` or caller-owned async `token_provider`. The client resolves the provider once per operation; it does not acquire or refresh OAuth tokens. Keep credentials out of URLs and committed configuration.

| Interface | Behavior |
| --- | --- |
| `DenseMemClient` | Async initialize, list_tools, remember, ingest_session, recall_memory, and trace_memory. |
| `SyncDenseMemClient` | Same core methods; rejects use inside an active event loop. |
| Typed requests/results | Typed dictionaries with `py.typed`; server discovery/validation remains authoritative. |
| Default deadline | 190 seconds total; a shorter positive finite timeout is configurable. |
| Current contract | `dense-mem.v2.8.0`; refresh discovery after upgrading. |

## Remember With Python

The following uses a caller-retained operation key:

```python
from densemem import RememberRequest

request: RememberRequest = {
    "target_space": "private",
    "idempotency_key": retained_operation_key,
    "evidence": [{
        "content": "Dense-Mem stores durable memory in PostgreSQL.",
        "source_type": "manual",
        "source": "Python example",
    }],
}
result = await client.remember(request)
```

Inspect Evidence dispositions, processing/search state, errors, and warnings. Trace takes an `evidence_id`; recall preserves server order, equivalent IDs, Evidence conflicts, topic hints, and degradations. The full protocol and lifecycle rules live in [Technical Reference]({{ '/Technical-Reference/' | relative_url }}) and [Memory Write Pipeline]({{ '/Write-Pipeline/' | relative_url }}).

## Exact Private Session Ingestion

```python
from densemem import SessionRequest

request: SessionRequest = {
    "idempotency_key": retained_session_operation_key,
    "framework": "generic",
    "app_name": "python-example",
    "user_id": "external-user-1",
    "session_id": "session-1",
    "events": [{
        "event_id": "user-event-1",
        "text": "  Ari uses Go. café 🧭\n",
        "occurred_at": "2026-11-11T10:00:00Z",
    }],
}
result = await client.ingest_session(request)
```

Keep exact immutable event text and timestamps. Authentication selects the private space; external IDs are provenance. The server must enable intake. Inspect `memory_outcome`: `no_memory` explicitly means no excerpts were selected, not a failed or pending write.

## Failures And Unknown Outcomes

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart LR
  Request["Retain complete request and key"] --> Call["Call client"]
  Call -->|"Terminal result"| Inspect["Inspect outcome and warnings"]
  Call -->|"Timeout / lost response"| Unknown["Outcome can be unknown"]
  Unknown --> Recovery["Only unchanged original request/key"]
  Inspect --> Action["Follow typed next_action"]
```

| Error | Meaning |
| --- | --- |
| `DenseMemAuthenticationError` | Token acquisition or HTTP 401/403. |
| `DenseMemTransportError` / `DenseMemProtocolError` | Transport failure or malformed MCP/response. |
| `DenseMemOperationError` | Actionable public failure or failed receipt, retained in `result`. |
| `DenseMemTimeoutError` | Deadline expired. |
| `DenseMemCancelledError` | Async cancellation; subclasses `asyncio.CancelledError`, preserving a returned cancellation receipt when available. |

A disconnect/cancellation can lose delivery after commit. With MCP SDK 1.30's protocol behavior, closing the client does not prove that server processing stopped. The core never automatically retries, rotates operation keys, or polls a status tool. Preserve the exact request and follow [replay guidance]({{ '/Write-Pipeline/#replay-and-recovery' | relative_url }}).

## Google ADK 2.14.1

```bash
python -m pip install '/path/to/densemem-VERSION-py3-none-any.whl[adk]'
```

```python
from densemem.adk import DenseMemMemoryService

memory = DenseMemMemoryService(endpoint, token=alice_token, bound_user_id="alice")
snapshot = session.model_copy(deep=True)
await memory.add_session_to_memory(snapshot)
response = await memory.search_memory(
    app_name=snapshot.app_name, user_id="alice", query="Ari Go"
)
```

Use actual ADK Session/Event types. A static token requires `bound_user_id` and rejects other users, including empty ingestion. For multiple users, resolve their distinct credentials through your existing credential manager:

```python
async def credential_provider(app_name: str, user_id: str) -> str:
    return await credentials.access_token(app_name, user_id)

memory = DenseMemMemoryService(endpoint, credential_provider=credential_provider)
await memory.add_events_to_memory(
    app_name=session.app_name, user_id=session.user_id,
    session_id=session.id, events=session.events,
)
```

| ADK behavior | Contract |
| --- | --- |
| Event selection | Exact visible user text, IDs, order, and UTC timestamps. Exclude assistant/system/tool/state/transcription/binary/thought content; unknown part shapes fail. |
| Batching | Sequential requests of at most 20 eligible events. An individual event is never truncated or split by the adapter. |
| Operations | `add_session_to_memory` and `add_events_to_memory` return None after all batches complete. Deltas require `session_id`; nonempty custom metadata and direct `add_memory` are unsupported. |
| Limits | Default 190-second deadline covers slot waiting, credential resolution, and all batches; default concurrency four public operations. |
| Retry identity | Deterministic `google-adk-v1` keys from application/user/session/ordered event identities. Retain the unchanged original snapshot. |

Earlier batches can commit before a later batch fails. Errors retain `completed_results` and, when attempted, the exact `failed_request`. A waiting timeout has no attempted request. Replay the unchanged snapshot or send the exact failed request through the core client; never alter text/order/timestamps to recover.

The adapter does not cache credentials or own OAuth refresh. Different external app/user IDs using one credential do not create separate authorization boundaries. Search retains Evidence IDs, equivalent IDs, and space kind in `MemoryEntry.custom_metadata["densemem"]`, with the complete bounded recall projection in `response.custom_metadata["densemem"]`. Empty/degraded results remain explicit; no extra trace calls or private/shared post-filtering are added.

## LangChain Core 1.5.4

```bash
python -m pip install '/path/to/densemem-VERSION-py3-none-any.whl[langchain]'
```

```python
from densemem.langchain import DenseMemRetriever

retriever = DenseMemRetriever(endpoint=endpoint, token=api_key, k=10)
documents = retriever.invoke("Which database does this project use?")
```

Inside an event loop, use:

```python
documents = await retriever.ainvoke("Which database does this project use?")
```

| Option or result | Contract |
| --- | --- |
| Authentication | Exactly one static token or async token_provider; no credential cache or token refresh. |
| `k` | Integer 1–50, default 10. |
| `recall_options` | `topic_ids`, `topic_limit`, `valid_at`, `known_at`, and `known_evidence_ids`. Query/limit/team/space and invocation-time overrides are rejected. |
| Documents | One per returned Evidence item in server order; ID is `evidence_id`, content is the exact server-bounded context. |
| `metadata["densemem"]` | Evidence/equivalent IDs, space kind, recall ID, related Topics, topic truncation, conflicts, search states, degradations, and suggested actions. Query-wide context does not imply per-document support. |
| Optional degradation | Available documents plus content-free `DenseMemRecallWarning`; its `result` retains the complete response, including empty results. |

Required failures remain typed errors; malformed mapping produces no partial documents. The adapter adds no reranking, deduplication, semantic writes, trace calls, or automatic retries. Sync invocation rejects an active event loop. Standard LangChain callbacks/tags/metadata and batch operations remain available; caller-configured callbacks receive ordinary query/document data.

## Pydantic AI 2.79.0 With Native MCP

Connect an existing Pydantic AI agent directly to Dense-Mem with `MCPToolset`. This recipe uses Python 3.11+ and does not need the `densemem` Python package. Start in a separate virtual environment: this native client stack resolves MCP SDK 2.x, while `densemem` supports SDK 1.x.

```bash
python -m venv .venv
. .venv/bin/activate
python -m pip install 'pydantic-ai-slim[mcp]==2.79.0' 'fastmcp-slim[client]==4.2.5'
```

Set `DENSEMEM_MCP_URL` to the full MCP endpoint copied from your portal and `DENSEMEM_API_KEY` to a current key with only the `read` scope, using your existing secret manager or shell environment. Keep the key out of URLs, prompts, tool arguments, logs, and committed files. The server uses that credential to select identity and visible tools. The `read` scope also permits private-memory writes: it does not mean read-only access. This example does not add per-user scoping.

Save this as `densemem_native.py`. Discovery runs without a language model or provider account and prints only visible tool names:

```python
import asyncio
import os

from fastmcp import Client
from fastmcp.client.transports import StreamableHttpTransport
from pydantic_ai.mcp import MCPToolset


def memory_toolset():
    transport = StreamableHttpTransport(
        os.environ["DENSEMEM_MCP_URL"],
        headers={"Authorization": f"Bearer {os.environ['DENSEMEM_API_KEY']}"},
    )
    return MCPToolset(Client(transport))


async def main():
    async with memory_toolset() as memory:
        for tool in await memory.list_tools():
            print(tool.name)


if __name__ == "__main__":
    asyncio.run(main())
```

```bash
python densemem_native.py
```

The explicit transport preserves Streamable HTTP even when your configured URL contains `/sse/` or ends in `/mcp/c/sse`; FastMCP URL inference can otherwise choose legacy SSE. The transport supplies the bearer header on HTTP operations, and the context manager closes the connection. This static-key recipe does not acquire or refresh OAuth tokens.

Attach the same toolset configuration to your existing model in your agent application:

```python
from pydantic_ai import Agent
from densemem_native import memory_toolset

async def answer(existing_model, question):
    memory = memory_toolset().filtered(
        lambda ctx, tool: tool.name in {"recall_memory", "trace_memory"}
    )
    agent = Agent(existing_model, toolsets=[memory])
    async with agent:
        return await agent.run(question)
```

Choose a model allowed to receive the requested memory. The agent decides when to call visible tools, such as `recall_memory` or `trace_memory`; attaching a toolset does not automatically ingest conversations or add memory middleware. The application filter selects only recall and trace tools for this agent; it is not authorization. Server scope and ownership checks remain authoritative. Discovery above prints the full server-visible catalog, including any private-memory write tools permitted by the credential. Refresh discovery when the endpoint or deployed feature set changes.

This recipe targets [Pydantic AI source at `2f7048fc`](https://github.com/pydantic/pydantic-ai/blob/2f7048fc121d9965c97bf2717263ece1a8cbddd7/pydantic_ai_slim/pydantic_ai/mcp.py) and [Dense-Mem source at `ecb645f6`](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/internal/tools/registry/contract.go). Package and source availability do not establish what is deployed at your configured endpoint; authenticated discovery is the authority for its available tools.

## Build And Validation

Framework extras pin `google-adk==2.14.1` and `langchain-core==1.5.4`, with `opentelemetry-api>=1.45.2` required by the ADK extra; missing/incompatible extras fail with actionable imports while the core remains usable. Installed-wheel checks, Python/MCP matrices, real server scenarios, artifact provenance, and shared-release publication are documented in [Development And Testing]({{ '/Development-And-Testing/#python-package-and-frameworks' | relative_url }}).
