# densemem Python client

Already have a remote MCP client? Copy the exact URL from **Connect**, choose
Streamable HTTP and follow [MCP Clients](https://markhuang.ai/docs/dense-mem/guides/mcp-clients)
to sign in and check access without writing memory. No Python package is required for that path.

The Dense-Mem Python core client uses the official MCP SDK. It supports Python
3.11–3.14 and MCP SDK 1.30 through the compatible 1.x line. Install the published
core client from the official [densemem PyPI project](https://pypi.org/project/densemem/):

~~~bash
python -m pip install densemem
~~~

To select a specific published client version, use an exact pin such as
`python -m pip install 'densemem==2.9.3'` ([v2.9.3 source](https://github.com/markhuangai/dense-mem/tree/49e87f4e7cf9077dad34ce3dd2ae4294e2f27153/packages/python)).
For an unpublished revision, build and verify its wheel using the development
checks below, then run `python -m pip install /path/to/densemem-VERSION-py3-none-any.whl`.

The optional adk extra provides the Google ADK 2.14.1 memory service.
The langchain extra provides a read-only LangChain Core 1.x retriever.
The core installs neither framework.

## Authentication and operations

~~~python
from densemem import DenseMemClient

client = DenseMemClient("https://memory.example.com/mcp", token=api_key)
tools = await client.list_tools()
~~~

Pass exactly one of token or token_provider. A provider is an async callable
returning a caller-owned access token. The client resolves it once per operation;
it does not acquire or refresh OAuth credentials. Use the URL from the portal’s
**Connect** dialog. For OAuth, supply a Dense-Mem access token for
the exact MCP resource, including its mount path and any named target.
Reconnect company-token clients through browser consent with a team key or
mapped employee sign-in. Choose the intended team and minimum permissions.

Never use a refresh token, browser cookie or Control token as the bearer.
Check the connected client's actual tool list. A team reader can still write
private memory. Retain the complete request and original operation key or
immutable ADK events and session ID before retrying a write.

The API key or grant supplies the team. Keep credentials in the bearer header. Configure
transport trust through the environment's certificate store when using a private CA.

For a Cloudflare Access Service Auth endpoint, source checkouts also accept one
static edge credential pair. Load all three credentials from operator-provided
values; Cloudflare checks the pair and Dense-Mem checks the separate bearer:

~~~python
import os
from densemem import CloudflareAccess, DenseMemClient

client = DenseMemClient(
    "https://memory.example.com/mcp",
    token=os.environ["DENSEMEM_API_KEY"],
    cloudflare_access=CloudflareAccess(
        client_id=os.environ["CF_ACCESS_CLIENT_ID"],
        client_secret=os.environ["CF_ACCESS_CLIENT_SECRET"],
    ),
)
tools = await client.list_tools()
~~~

The same keyword is supported by SyncDenseMemClient, DenseMemMemoryService and
DenseMemRetriever, including their caller-owned token providers. The pair sends
only CF-Access-Client-Id and CF-Access-Client-Secret; it cannot override the bearer
or MCP headers. Use HTTPS for an Access endpoint. Local development can use
literal loopback IP addresses such as `http://127.0.0.1:8080/mcp` or
`http://[::1]:8080/mcp`. Those HTTP requests bypass environment proxies.
Credentials are not forwarded to another origin. Replacing the
static Access service token requires constructing a new client. This source
feature does not imply that a package containing it has been published.

Each call owns its SDK session, initialization and transport cleanup. The default
190-second total deadline allows the server's bounded 180-second write processing.
A shorter positive finite timeout is supported through the timeout constructor
argument. The synchronous SyncDenseMemClient exposes the same methods and rejects
use inside an active event loop.

Methods are initialize, list_tools, remember, ingest_session, recall_memory,
trace_memory and retract_evidence. Requests/results are typed dictionaries with py.typed. Server
validation and authenticated discovery remain authoritative. Current-server
compatibility is dense-mem.v2.8.0. Refresh tool discovery after upgrading.
Retired proposal fields fail validation before provider work.

## Per-tool progress

Pass a keyword-only progress_callback to remember, ingest_session, recall_memory
or trace_memory on either client:

~~~python
def display_progress(progress: float, total: float | None, message: str | None) -> None:
    print(progress, total, message)

result = await client.remember(request, progress_callback=display_progress)
~~~

Observers may be short regular functions or return an awaitable. They run inside
the operation's deadline and must return promptly; synchronous work blocks its
event loop. The official MCP SDK owns the per-request token and routes updates
to that operation. Omitting the callback keeps terminal-only behavior.

Progress is nonterminal: displayed stages can precede a later failure and never
prove that data was written. Only the final result or typed exception determines
the outcome. An ordinary observer exception disables that observer for the call
and emits one content-free warning containing the operation name; the normal
terminal receipt remains authoritative. Caller cancellation still interrupts
the operation. There is no progress polling, automatic retry or background task
after the call returns.

## Complete Remember request and safe replay

~~~python
from densemem import RememberRequest

request: RememberRequest = {
    "target_space": "team_shared",
    "idempotency_key": retained_operation_key,
    "evidence": [{
        "content": "Dense-Mem stores durable memory in PostgreSQL.",
        "source_type": "manual",
        "source": "Python core example",
        "metadata": {"origin": "python-example"},
    }],
}
result = await client.remember(request)
~~~

Retain the complete request and key before sending. Replay the unchanged request
including target, metadata, and key to reconcile an unknown outcome. The client
never retries automatically or invents defaults. Legacy operation keys return
non-retryable retired_contract guidance without duplicating accepted Evidence.

Choose private for personal memory and team_shared for team knowledge.
Authentication selects the actual team, owner, and space. Every credential has
separate private memory. Team-read-only credentials may remember privately;
shared writes require current permission. Personal keys always have read-only
team access. Employee consent adds their same-team notes to private reads
without changing the key's private write target. The server never redirects a denied
shared write.

Inspect Evidence outcomes, search states, and explicit warnings. Recall preserves
server order, equivalent IDs, Evidence conflicts, topic hints, and degradations.
Trace takes an evidence_id.

## Recall metadata equality

Recall accepts an optional `metadata_filter: dict[str, str]`, for example
`{"query": "deployment", "metadata_filter": {"project.id": "Atlas", "region": "east"}}`.
All literal top-level keys and string values must match one visible occurrence
before candidate limits; dots are ordinary characters. Case and whitespace stay
exact. Missing, null and numeric values do not match strings. Supply 1–50 entries
within 16,384 encoded JSON bytes. Internal keys `contract_authority`,
`contract_source_group`, `supersedes_evidence_ids` and
`conflict_resolution_deletion_only` are reserved. Query or Topic IDs remain
required. This per-call field is supported by MCP and the typed Python request;
the browser Recall query DTO does not accept it. Related Topic counts respect
the filter; authorized conflict context remains complete.

## Retract incorrect Evidence

```python
from densemem import RetractEvidenceRequest, RetractEvidenceResult

retraction: RetractEvidenceRequest = {
    "evidence_ids": [incorrect_evidence_id],
    "reason": "This statement was attributed to the wrong person.",
    "idempotency_key": retained_retraction_key,
}
retracted: RetractEvidenceResult = await client.retract_evidence(retraction)
```

SyncDenseMemClient exposes the same method. A completed result contains
`decision_id`, `processing_state` (`completed`) and `retracted_evidence_ids`.
The server validates the request and current authenticated ownership and write
permission. The client preserves IDs, reason and key exactly; it does not fetch
state first, generate a key or automatically retry.

Retraction removes Evidence from eligible future recall while preserving its
original content, provenance and lifecycle history. It is not physical erasure.
Retain the complete request and key before sending. After an unknown outcome,
replay only that unchanged request/key to recover the same decision. Follow typed
server guidance if authorization or authoritative state has changed.

## Exact private session ingestion

~~~python
from densemem import SessionRequest

request: SessionRequest = {
    "idempotency_key": retained_session_operation_key,
    "framework": "generic",
    "app_name": "python-example",
    "user_id": "external-user-1",
    "session_id": "session-1",
    "events": [
        {
            "event_id": "user-event-1",
            "text": "  Ari uses Go. café 🧭\n",
            "occurred_at": "2026-10-11T12:00:00Z",
        }
    ],
}
result = await client.ingest_session(request)
~~~

Send only exact user-authored events. Event IDs/text/timestamps are immutable;
the server owns chunking and extraction. External identifiers are provenance,
never authorization or private-space selection. The server must enable session
ingestion and the caller must have effective private write access. Every active
credential has its own private space, including team-read-only credentials;
SSO sessions use their user/team membership's separate private space. Discovery
hides unavailable tools. Remember requires its explicit target.
Session acceptance is atomic across the request. The server selects exact
current-event excerpts with original offsets using session_evidence_excerpts_v2.
Empty extraction returns memory_outcome no_memory with search_state not_required.

## Failures and unknown outcomes

DenseMemAuthenticationError reports token acquisition or HTTP 401/403 failures.
DenseMemTransportError reports network/HTTP failure. DenseMemProtocolError
reports MCP/response failure. DenseMemOperationError preserves actionable public
errors and failed receipts in result, with code, reason_code, retryable,
next_action, remediation, correlation_id and submission_id when returned.
All DenseMemError subclasses expose retry_after_seconds as an integer or None.
HTTP 429/503 Retry-After takes precedence when valid; delta-seconds and HTTP-date
values are supported, future dates round up and past dates yield zero. Otherwise,
a nonnegative integer from the primary structured public error is retained.
Missing or invalid hints yield None. Zero is a valid delay. The result receipt and
retryable guidance remain unchanged; callers own any wait and replay of the same
request/key. The client never sleeps or retries automatically.
DenseMemTimeoutError reports deadlines. DenseMemCancelledError subclasses
asyncio.CancelledError and preserves a returned cancellation receipt if present.

A local timeout, disconnect or cancellation can lose a response after a commit.
An absent receipt means unknown outcome, not a fabricated failed submission.
Recovery uses only the unchanged original request/key. There is no polling,
status tool, background readiness loop or automatic new-key recovery.

SDK 1.30 negotiates protocol 2025-11-25. Local cancellation closes the client's
resources; the server can continue processing under this older protocol and may
commit or reach its bounded deadline. Cancellation does not prove that a write
was prevented. Retain the unchanged request/key for recovery.


## Google ADK 2.14.1

Install the published client with the adk extra:

~~~bash
python -m pip install 'densemem[adk]'
~~~

~~~python
from densemem.adk import DenseMemMemoryService

memory = DenseMemMemoryService(endpoint, token=alice_token, bound_user_id="alice")
snapshot = session.model_copy(deep=True)
await memory.add_session_to_memory(snapshot)
response = await memory.search_memory(app_name=snapshot.app_name, user_id="alice", query="Ari Go")
~~~

Use the actual ADK Session and Event types. The runnable adk_memory.py example
retains a fixed session ID, event ID and timestamp. Both add_session_to_memory
and add_events_to_memory return None only after every batch completes. Direct
add_memory raises NotImplementedError. Event deltas require a nonempty session_id;
nonempty custom_metadata is rejected. Events retain their exact visible user
text, IDs, order and UTC timestamps. Assistant, system, tool, state, transcription,
binary and thought content are excluded. Unknown part shapes fail before ingestion.

For multiple users, supply a caller-owned async provider instead of a static token:

~~~python
async def credential_provider(app_name: str, user_id: str) -> str:
    return await credentials.access_token(app_name, user_id)

memory = DenseMemMemoryService(endpoint, credential_provider=credential_provider)
await memory.add_events_to_memory(
    app_name=session.app_name, user_id=session.user_id,
    session_id=session.id, events=session.events,
)
~~~

Return the correct Dense-Mem credential for each application/user pair. The
adapter resolves it once per server request, supports caller-managed rotation,
and never owns OAuth refresh or caches user credentials. Static credentials
require bound_user_id and reject every other user, including empty ingestion.
External application/user/session IDs are provenance; credentials determine
private-space isolation and authorized shared reads. Different application IDs
using one credential do not create separate authorization boundaries.

Calls automatically send sequential batches of at most 20 eligible events.
The default 190-second deadline includes slot waiting, credential resolution,
and every batch; timeout is configurable. max_concurrency defaults to four
public operations. Server token and payload limits still apply, and an individual
event is never truncated or split by the adapter.

Each batch has a deterministic google-adk-v1 key derived from application, user,
session and ordered event identities. Keep the original snapshot until completion.
An earlier batch can commit before a later batch fails. Existing Dense-Mem error
classes retain result and available submission/correlation IDs; completed_results
contains earlier terminal receipts and failed_request contains the exact attempted
request, when a request was attempted. A timeout while waiting has no failed_request.
The batch with an unknown receipt may have committed. Replay only the unchanged
original snapshot, or send the complete unchanged failed_request through the core
client. Do not change text, timestamps, ordering or metadata to recover. Completed
batches replay safely; there is no automatic retry, key rotation or readiness polling.
A completed no-fact result is valid and does not promise a searchable memory.

Search preserves server order, evidence IDs, equivalent IDs and space kind in
MemoryEntry.custom_metadata["densemem"]. The compatible response subclass retains
the entire bounded recall result in response.custom_metadata["densemem"], including
conflicts and degradations on an empty result. Missing author/timestamps remain
unset. The adapter does not add trace calls or post-filter authorized shared memory.

The extra is pinned to google-adk==2.14.1 and requires opentelemetry-api>=1.45.2. Core and extra installed-wheel checks,
Python 3.11–3.14 and MCP SDK minimum/latest matrices, and google_adk_memory E2E
are release gates. Package releases and documentation publication run independently.

## Development and release

Run packages/python/scripts/check.sh for lint/type/async tests, installed-wheel
checks, reproducible wheel/sdist builds, vulnerability scanning and SBOM. Run
packages/python/scripts/matrix.sh with a new output directory for the Python
version matrix. Each CI job runs the full package checks. The slim matrix covers
Python 3.11 through 3.14 with the latest SDK and 3.12 with minimum dependencies.
Coverage combines executed statements across the installed core, ADK, LangChain
and full LangChain environments by wheel path. Modules that no test imports
remain in the total. CI reports this baseline separately from Go and JavaScript.

Run `scripts/e2e.sh` with `python_client`, `google_adk_memory` or
`langchain_retriever` for the corresponding real server checks. Each scenario
builds a wheel from the tested source, installs it in a fresh environment with
the dependencies for that scenario, and runs `pip check` before calling the server.
The `python_client` scenario runs the full package checks on Ubuntu Noble and
uses the wheel they verified. The two adapter scenarios build their own wheels
without repeating the package suite. Include `python_client` when you need the
full Ubuntu package checks alongside an adapter test.

The [source examples](https://github.com/markhuangai/dense-mem/tree/main/packages/python/examples)
read the full URL from `DENSEMEM_ENDPOINT` and a key or access token from
`DENSEMEM_TOKEN`. Supply them privately. Only `remember.py` and `session.py`
require `DENSEMEM_OPERATION_KEY`. Use a distinct retained key for each write
and repeat the exact request on retry. Both scripts write private memory.
`adk_memory.py` submits a fixed session and searches as its bound user.
`langchain_retriever.py` reads and prints visible documents. Run examples
only with an intended identity and a private output destination.

The root [dependency exception policy](../../dependency-exceptions.json) is the
sole source of approved Go and Python vulnerability exceptions. It records exact
advisories, dependencies, versions, ADK prerequisites, reasons, approval links,
and exclusive UTC expiry dates. Both scanners resolve it from their repository
location, independently of the working directory; environment variables cannot
replace approvals. Missing or invalid policy fails closed. Empty sections grant
no exceptions. Scans still run and retain complete reports in output files or
console logs. Other findings, skipped dependencies and scanner failures remain
blocking, and enforcement resumes automatically at expiry. Remove an exception
sooner when compatible dependencies support its patched version.

The prerelease and stable workflows call `publish-python.yml`. An unprivileged
job builds a stamped wheel and source archive, repeats the build, rebuilds the
wheel from source and runs the host suite. All five slim jobs install the same
wheel. Each checks the exact pair before and after installation. Attestation
requires five matching installation receipts for that build. Publishers run
the verification script from the trusted workflow revision and check the tag,
source, filenames and hashes before uploading. The calling release workflow
owns PyPI upload. Manual recovery publishes directly from `publish-python.yml`.

A release can reuse a functional suite from a successful CI Push for the exact
source. The latest real job attempt must match the interpreter, image, OS,
tools, resolved dependencies, test inputs, policy and distribution contents.
Only verified version and source stamps may differ. Missing or expired evidence
and changed inputs run the affected suite again. Conflicting identity or
altered proof blocks publication. Installation, metadata, extras, audits,
software bills of materials and PyPI verification always run on the selected
release files. Host checks have no matching slim proof and run in full.

Automatic RC verification may stamp a proposed
version before its tag exists. Upload requires that the immutable real tag
resolve to the exact verified source. PR branches cannot publish. Python shares the server release version: v2.6.6-rc.10
becomes 2.6.6rc10 and v2.6.6 becomes 2.6.6. The checkout's 0.0.0 version is for local
development; release builds stamp the selected tag's version and exact Source URL
into artifact metadata without changing Git history.

Change detection compares packages/python with the last successfully published
Python source recorded on PyPI. Unchanged prereleases are skipped, and publishing
a final version after a Python RC does not require another code change. Incomplete
uploads remain eligible; retries verify every existing artifact's SHA-256 before
uploading missing files. The manual publish-python workflow accepts the same shared
tag for recovery. Never overwrite an existing version or silently accept different
bytes; a broken prerelease may be yanked through a separate maintainer action.

Verify control of the densemem PyPI name and register trusted publishers for
markhuangai/dense-mem, workflows release-rc.yml, release.yml and publish-python.yml,
each with environment pypi. For a new project, configure one pending publisher for
the first publishing workflow; after it creates the project, register the other
two as normal project publishers before using those paths. PyPI does not support
reusable workflows as trusted publishers. This repository does not register
publishers or change account settings. Release builds retain the
installed-wheel/version matrix, reproducibility,
vulnerability scan, SBOM and provenance gates.

## LangChain Core 1.x

Install the published client with the langchain extra:

~~~bash
python -m pip install 'densemem[langchain]'
~~~

~~~python
from densemem.langchain import DenseMemRetriever

retriever = DenseMemRetriever(endpoint=endpoint, token=api_key, k=10)
documents = retriever.invoke("Which database does this project use?")
~~~

Use native async retrieval inside an event loop:

~~~python
documents = await retriever.ainvoke("Which database does this project use?")
~~~

Pass exactly one static token or caller-owned async token_provider. Credential
resolution happens once per invocation; the client owns no token refresh or
credential cache. Authentication determines the team and allowed private/shared
spaces. The default total timeout is 190 seconds. Sync invocation rejects a
running event loop; use ainvoke there. Standard LangChain callbacks, tags,
metadata and batch/abatch behavior remain available. The adapter adds no content
or credential logging; caller-configured LangChain callbacks receive the normal
queries and returned Documents.

Remove `valid_at` before upgrading to the first server build containing #1200,
even if its value is `None`. The updated LangChain adapter rejects this option
at construction. Raw calls through the core client surface the server’s
`DenseMemProtocolError`. Use `known_at` only for an RFC 3339 recording cutoff.
Omit it for current search. A cutoff between revisions can miss both versions.

k defaults to 10 and accepts only integers from 1 through 50. recall_options
accepts topic_ids, topic_limit, known_at, known_evidence_ids, and
metadata_filter. Values pass to the server unchanged and are validated there. Query, limit, team and space overrides are
rejected; invocation-time recall overrides are unsupported. Options are copied
for each call. Server validation and authorization remain authoritative.

Each returned evidence item becomes one Document in server order. Document.id
is its evidence_id, and page_content is the exact server-bounded context without
additional truncation. Document.metadata["densemem"] contains evidence_id,
equivalent_evidence_ids, equivalents_truncated, space_kind, recall_id,
related_topics, topics_truncated, conflicts, search_states and degradations. Upgrade the LangChain adapter before upgrading a server that removes Recall feedback. Earlier adapters require the retired `suggested_actions` field and reject results without it. Topic hints describe the query and support bounded
follow-up through 1–10 unique topic_ids without descendant expansion. The current public
response exposes no document scores, ranks or source URLs, so none are invented.
Identical private and shared text remains separate Documents.

Optional degradation returns the available Documents and emits
DenseMemRecallWarning from densemem.langchain. Its message contains no recalled
content; its result attribute retains the complete public response, including
when the document list is empty. Capture this category with Python's warnings
API when the application needs those details. Required server failures remain
typed Dense-Mem errors, and malformed recall mapping raises DenseMemProtocolError
without partial documents. The adapter performs no reranking, deduplication,
semantic writes, trace calls or automatic retry. It provides no BaseStore, chat
history, cache, checkpointer or session-ingestion API.

The extra supports langchain-core>=1.5.4,<2 and declares packaging>=23.2 for its
PEP 440 compatibility check. It installs neither the top-level langchain package
nor ADK. Existing LangChain 1.x applications can install the verified wheel
alongside their framework. An absent or incompatible dependency raises an
actionable ImportError based on the installed wheel's declared requirement;
the framework-free core remains usable.
The runnable examples/langchain_retriever.py uses DENSEMEM_ENDPOINT and
DENSEMEM_TOKEN. Package checks cover core, each isolated extra and combined-extra
compatibility, installed artifacts, Python 3.11–3.14, the existing MCP SDK matrix,
minimum/current Core and current full LangChain compatibility, reproducibility,
vulnerability scans and SBOMs. The registered production scenario
is scripts/e2e.sh langchain_retriever. Publication uses the existing shared server
release version and publishing gates.
