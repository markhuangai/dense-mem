---
title: "Framework Integrations"
permalink: "/Framework-Integrations/"
legacy_source: "Framework-Integrations.md"
workflows: ["client","session"]
---

# Framework Integrations

The Python package provides a typed MCP core client, a Google ADK memory service, and a read-only LangChain retriever. Python 3.11–3.14 and MCP SDK `>=1.30.0,<2` are supported. Install the published core client from the official [densemem PyPI project](https://pypi.org/project/densemem/):

```bash
python -m pip install densemem
```

The core installs neither framework. Use the `adk` or `langchain` extra shown below for the corresponding integration. To select a specific published client version, use an exact pin such as `python -m pip install 'densemem==2.9.3'` ([v2.9.3 source](https://github.com/markhuangai/dense-mem/tree/49e87f4e7cf9077dad34ce3dd2ae4294e2f27153/packages/python)).

For an unpublished revision, build and verify its wheel using the [development checks]({{ '/Development-And-Testing/#python-package-and-frameworks' | relative_url }}), then run `python -m pip install /path/to/densemem-VERSION-py3-none-any.whl`.

### Run The Copied Python Examples

A build containing guided setup offers **Python**, **Google ADK**, and **LangChain**, each with a **Static API key** or **Caller OAuth access token**. Select and copy one complete program from [Connect]({{ '/MCP-Clients/#copy-a-client-example' | relative_url }}). Start in an empty directory with Python 3.11–3.14 and save the copy unchanged as `connect.py`. For source previews, use **one verified wheel from the same application source** rather than assuming the latest public package matches. Set `WHEEL` to its absolute filename.

```bash
python3 -m venv .venv
. .venv/bin/activate
python -m pip install "${WHEEL:?set the absolute wheel filename}"
python -m pip check
python connect.py
```

That installs the **Python** core example. For **Google ADK** or **LangChain**, start in a separate empty directory and fresh virtual environment; replace only the install line with `python -m pip install "${WHEEL}[adk]"` or `python -m pip install "${WHEEL}[langchain]"`. Prepare the selected credential and operation keys privately **before** running any copy. The core requires `mcp>=1.30.0,<2`; the ADK extra pins `google-adk==2.14.1`; the LangChain extra supports `langchain-core>=1.5.4,<2`. A core install does not install either framework.

For ADK, resolve the credential for the actual **(app name, user ID)** pair, not one global token shared across arbitrary callers. The copy runs Recall and Trace even when session ingest is disabled or not granted. Before running it, make sure its Recall query has matching Evidence visible to the same API key or OAuth access token the copy uses. If needed, have an already authorized writer add it in a space that credential can read rather than adding write scopes to the reader.

The optional session write runs only when the copied requests include it and the server advertises `ingest_session` to that bearer. `ADK session verified` reports that operation separately from `Recall and Trace verified`. For replay, retain the immutable events and session ID.

For LangChain, create matching visible Evidence beforehand: the retriever does not add a memory when nothing is found. The server, not the examples, controls which tools and spaces the actual bearer can use.

## Authentication And Operations

```python
from densemem import DenseMemClient

client = DenseMemClient(endpoint, token=api_key)
tools = await client.list_tools()
```

`endpoint` is the public MCP URL from the portal’s **Connect** dialog, typically `https://memory.example.com/mcp`. Supply exactly one static `token` or caller-owned async `token_provider`. The client resolves the provider once per operation; it does not acquire or refresh OAuth tokens. Keep credentials out of URLs and committed configuration.

The pinned [Python source](https://github.com/markhuangai/dense-mem/blob/53029344dc7d2a8c7d4e6f6d55e729d8a51428e1/packages/python/README.md) supports Cloudflare Access Service Auth. Use this revision until your installed release includes `CloudflareAccess`. Publishing this guide does not publish a containing wheel.

```bash
python -m pip install 'densemem @ git+https://github.com/markhuangai/dense-mem.git@53029344dc7d2a8c7d4e6f6d55e729d8a51428e1#subdirectory=packages/python'
```

Set the endpoint and three credentials through operator-provided environment values, then run this discovery example as a Python script:

```python
import asyncio
import os

from densemem import CloudflareAccess, DenseMemClient


async def main():
    client = DenseMemClient(
        os.environ["DENSEMEM_ENDPOINT"],
        token=os.environ["DENSEMEM_API_KEY"],
        cloudflare_access=CloudflareAccess(
            client_id=os.environ["CF_ACCESS_CLIENT_ID"],
            client_secret=os.environ["CF_ACCESS_CLIENT_SECRET"],
        ),
    )
    tools = await client.list_tools()
    print(len(tools.tools))


asyncio.run(main())
```

Cloudflare validates `CF-Access-Client-Id` and `CF-Access-Client-Secret` at the edge. The Dense-Mem bearer selects the authenticated caller and private space. Keep distinct caller credentials through the existing `token` or per-user provider. The same `cloudflare_access` keyword works with `SyncDenseMemClient`, `DenseMemMemoryService`, and `DenseMemRetriever`, including their credential providers. After replacing the static Access service token, construct a new client or adapter with the new pair.

| Interface | Behavior |
| --- | --- |
| `DenseMemClient` | Async initialize, list_tools, remember, ingest_session, recall_memory, trace_memory, and retract_evidence. |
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

### Per-Call Progress

To display progress for the request above, replace the terminal-only call with:

```python
def display_progress(progress: float, total: float | None, message: str | None) -> None:
    print(progress, total, message)

result = await client.remember(request, progress_callback=display_progress)
```

The keyword-only `progress_callback` is supported by `remember`, `ingest_session`, `recall_memory`, and `trace_memory` on both async and sync clients. It receives a progress number, optional total, and optional message. Observers may be short regular functions or return an awaitable. They must return promptly within the existing operation deadline; synchronous work blocks the event loop. Omitting the callback preserves terminal-only behavior.

Progress is nonterminal: a displayed stage can precede a later tool failure and does not confirm a write. Only the final response establishes the outcome. An ordinary observer exception disables that observer for the call and emits one content-free warning containing the operation name; the terminal receipt remains authoritative. Caller cancellation still interrupts the operation.

This API is implemented in [application source commit `602b0a0`](https://github.com/markhuangai/dense-mem/blob/602b0a02f96e5f8349e319fabccb4bc22f0b6681/packages/python/src/densemem/client.py). Source availability does not establish publication in a released wheel; use a verified wheel containing that change.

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

## Retract Incorrect Evidence

Select an Evidence ID you own and retain a distinct retraction key before sending:

```python
from densemem import RetractEvidenceRequest

retraction: RetractEvidenceRequest = {
    "evidence_ids": [incorrect_evidence_id],
    "reason": "This statement was attributed to the wrong person.",
    "idempotency_key": retained_retraction_key,
}
retracted = await client.retract_evidence(retraction)
```

`SyncDenseMemClient.retract_evidence(retraction)` uses the same request and result shape without `await`. A completed receipt contains `decision_id`, `processing_state` (`completed`), and `retracted_evidence_ids`. The server validates current authenticated ownership and write permission; read access alone does not grant retraction authority.

Retracted Evidence is excluded from future eligible recall. Authorized trace retains original content, provenance, and lifecycle history: retraction is not physical erasure. See [Evidence lifecycle]({{ '/Evidence-Model-And-Lifecycle/#lifecycle' | relative_url }}) for the lifecycle contract.

After an unknown outcome, reconcile using exactly the original request and key. The client does not automatically retry or generate a new key. Follow typed server guidance if authorization or authoritative state has changed.

The Python binding is available in [application source commit `d752b60`](https://github.com/markhuangai/dense-mem/blob/d752b609b9602277677e1bf456e73982fcabad73/packages/python/src/densemem/client.py). Source availability does not establish publication in a released wheel; use a verified wheel containing that change.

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

On a caught `DenseMemError`, inspect `exc.retry_after_seconds`: an optional integer delay. A valid HTTP 429/503 `Retry-After` takes precedence over nonnegative integer timing in the primary structured public error. Zero is meaningful; absent or unusable hints yield `None`. A delay does not grant retry permission: inspect `retryable`, `next_action`, and any terminal receipt. The client never sleeps or replays automatically; callers own any wait and permitted replay of the unchanged original request/key.

This property is available in [Python client source at revision `2c751eddfa68`](https://github.com/markhuangai/dense-mem/blob/2c751eddfa6811d66cd570714ea2e65bbcc7d98f/packages/python/README.md#failures-and-unknown-outcomes). Use a verified wheel containing that change; source availability does not establish availability in an already published wheel.

A disconnect/cancellation can lose delivery after commit. With MCP SDK 1.30's protocol behavior, closing the client does not prove that server processing stopped. The core never automatically retries, rotates operation keys, or polls a status tool. Preserve the exact request and follow [replay guidance]({{ '/Write-Pipeline/#replay-and-recovery' | relative_url }}).

## Google ADK 2.14.1

```bash
python -m pip install 'densemem[adk]'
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

The LangChain extra supports **`langchain-core>=1.5.4,<2`**. Install a verified wheel built from the linked source revision or a release containing it. Older wheels can still require exactly Core 1.5.4. See the [package metadata and adapter source](https://github.com/markhuangai/dense-mem/tree/195243df2bb3d5d412ba7db8a61bab0e8f46efdf/packages/python).

For an existing LangChain 1.x application, install the source-matched wheel extra together with the full `langchain` distribution. The following clean-environment example resolves current LangChain `>=1.5.2,<2` and its compatible Core version together.

```bash
python3 -m venv .venv-langchain
. .venv-langchain/bin/activate
python -m pip install '/path/to/densemem-VERSION-py3-none-any.whl[langchain]' 'langchain>=1.5.2,<2'
python -m pip check
```

In an existing environment, use the same co-install command with the application's other dependency constraints. A conflicting application pin still needs to be reconciled; do not bypass dependency resolution with `--no-deps`.

For the retriever and Core interfaces alone, install the extra without the full LangChain distribution.

```bash
python -m pip install 'densemem[langchain]'
```

The adapter checks the installed Core version against the requirement in the installed Dense-Mem package metadata. Keep the wheel and source revision matched when diagnosing an import error.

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
| `recall_options` | `topic_ids`, `topic_limit`, `valid_at`, `known_at`, `known_evidence_ids`, and `metadata_filter` (on a supporting adapter/server revision; see [metadata equality]({{ '/Technical-Reference/#metadata-equality' | relative_url }})). Query/limit/team/space and invocation-time overrides are rejected. |
| Documents | One per returned Evidence item in server order; ID is `evidence_id`, content is the exact server-bounded context. |
| `metadata["densemem"]` | Evidence/equivalent IDs, space kind, recall ID, related Topics, topic truncation, conflicts, search states, degradations, and suggested actions. Query-wide context does not imply per-document support. |
| Optional degradation | Available documents plus content-free `DenseMemRecallWarning`; its `result` retains the complete response, including empty results. |

Required failures remain typed errors; malformed mapping produces no partial documents. The adapter adds no reranking, deduplication, semantic writes, trace calls, or automatic retries. Sync invocation rejects an active event loop. Standard LangChain callbacks/tags/metadata and batch operations remain available; caller-configured callbacks receive ordinary query/document data.

## LangGraph 1.2.25: Explicit Private Memory

Use the core client directly; no Dense-Mem framework extra or separate chatbot model is required by this graph. Install a verified core wheel built from application source [`ecb645f`](https://github.com/markhuangai/dense-mem/tree/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/packages/python), alongside the pinned LangGraph release:

```bash
python -m pip install /path/to/source-matched/densemem-VERSION-py3-none-any.whl 'langgraph==1.2.25'
```

Save this as `private_memory_graph.py`. The trusted host supplies `DENSEMEM_ENDPOINT`, `DENSEMEM_TOKEN`, and a previously retained `DENSEMEM_OPERATION_KEY` through its environment. Before the initial call, retain the original text and key together with the fixed request fields shown below; this example uses fixed original Evidence. Run with `python private_memory_graph.py`.

```python
import asyncio
import json
import os
from dataclasses import dataclass
from typing import Literal, NotRequired, TypedDict

from densemem import (
    DenseMemClient, RecallResult, RememberRequest, RememberResult,
)
from langgraph.graph import END, START, StateGraph
from langgraph.runtime import Runtime


@dataclass(frozen=True)
class Context:
    client: DenseMemClient


class State(TypedDict):
    operation: Literal["write", "read"]
    original_text: NotRequired[str]
    operation_key: NotRequired[str]
    query: NotRequired[str]
    result: NotRequired[RememberResult | RecallResult]


async def memory(state: State, runtime: Runtime[Context]) -> dict:
    client = runtime.context.client
    if state["operation"] == "write":
        request: RememberRequest = {
            "target_space": "private",
            "idempotency_key": state["operation_key"],
            "evidence": [{
                "content": state["original_text"],
                "source_type": "manual",
                "source": "LangGraph example",
            }],
        }
        result = await client.remember(request)
    elif state["operation"] == "read":
        result = await client.recall_memory({"query": state["query"], "limit": 5})
    else:
        raise ValueError("operation must be write or read")
    return {"result": result}


builder = StateGraph(State, context_schema=Context)
builder.add_node("memory", memory)
builder.add_edge(START, "memory")
builder.add_edge("memory", END)
graph = builder.compile()


async def main() -> None:
    client = DenseMemClient(
        os.environ["DENSEMEM_ENDPOINT"], token=os.environ["DENSEMEM_TOKEN"]
    )
    context = Context(client=client)
    original_input: State = {
        "operation": "write",
        "original_text": "Ari prefers Python for prototypes.",
        "operation_key": os.environ["DENSEMEM_OPERATION_KEY"],
    }
    written = await graph.ainvoke(original_input, context=context)
    print(json.dumps(written["result"], ensure_ascii=False))
    recalled = await graph.ainvoke(
        {"operation": "read", "query": "Ari prototypes"},
        context=context,
    )
    print(json.dumps(recalled["result"], ensure_ascii=False))


if __name__ == "__main__":
    asyncio.run(main())
```

Each invocation makes one operation and terminates at `END`. The write submits only the original text, unchanged; the read calls Recall only. Recall may also include authorized team-shared Evidence; a private write does not make Recall a private-only search.

```mermaid
flowchart LR
  Host[Trusted host selects client] --> Run[Invoke with run context]
  Run --> Operation{Explicit operation}
  Operation -->|write original Evidence| Remember[Remember private]
  Operation -->|read query| Recall[Recall]
  Remember --> End[Return service result and END]
  Recall --> End
```

For multiple users, the authenticated host selects each user's credential-bound `DenseMemClient` and passes a fresh `Context(client=selected_client)` to the same `graph.ainvoke`. Never select credentials from graph input, a user string, `thread_id`, or a checkpoint. Using one credential for multiple users pools their private memory. Credentials stay outside graph state and printed results; keep run context out of logs and tracing exports.

Graph execution state and any checkpoints track a computation; Dense-Mem Evidence is durable server memory. Do not submit recalled context, node output, or a checkpoint as new Evidence. After a timeout, disconnect, or unknown outcome, preserve the same credential, original text, key, and fixed request fields; follow [Failures And Unknown Outcomes](#failures-and-unknown-outcomes). A changed original submission needs a new key.

Typed client failures propagate through `ainvoke`. The printed service responses retain Remember dispositions, warnings and search state, and Recall `degradations`, conflicts and suggested actions; inspect these before treating the operation as successful.

The API behavior is verified in the [pinned core client source](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/packages/python/src/densemem/client.py). Per-invocation client routing alone does not prove server isolation: the [real-server Python E2E](https://github.com/markhuangai/dense-mem/blob/ecb645f65f469e6f94b4c2ec4aa7ce55caaeae34/packages/python/tests/e2e.py) checks private ownership, replay and foreign-profile rejection against PostgreSQL ([successful job](https://github.com/markhuangai/dense-mem/actions/runs/47459097631/job/145485370125)). These are source and validation references, not a claim that this revision is released or deployed.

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

The ADK extra pins `google-adk==2.14.1` and requires `opentelemetry-api>=1.45.2`. The LangChain extra uses the Core range documented above and requires `packaging>=23.2`; missing/incompatible extras fail with actionable imports while the core remains usable. Installed-wheel checks, Python/MCP matrices, real server scenarios, artifact provenance, and shared-release publication are documented in [Development And Testing]({{ '/Development-And-Testing/#python-package-and-frameworks' | relative_url }}).
