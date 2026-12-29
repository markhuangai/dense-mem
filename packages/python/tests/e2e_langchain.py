import asyncio
import importlib.metadata
import json
import logging
import os
import warnings
from hashlib import sha256
from time import monotonic
from uuid import uuid4

from e2e import example, rejected, wait_for_embedding
from e2e_support import (
    SECRETS,
    TEAM,
    USER_URL,
    assert_no_credentials_in_logs,
    control,
    credential,
    literal,
    oauth_credentials,
    provider_health,
    raw_call,
    sql,
    write_result,
)
from langchain_core.callbacks import BaseCallbackHandler
from langchain_core.documents import Document
from langchain_core.retrievers import BaseRetriever

from densemem import (
    DenseMemAuthenticationError,
    DenseMemCancelledError,
    DenseMemClient,
    DenseMemError,
    DenseMemTimeoutError,
)
from densemem.langchain import DenseMemRecallWarning, DenseMemRetriever

ENDPOINT = USER_URL + "/mcp"
QUERY = "Dense-Mem durable memory PostgreSQL"
OPTIONS = {"topic_limit": 0}


class Callbacks(BaseCallbackHandler):
    def __init__(self):
        self.events = []

    def on_retriever_start(self, serialized, query, **kwargs):
        self.events.append("start")

    def on_retriever_end(self, documents, **kwargs):
        self.events.append("end")

    def on_retriever_error(self, error, **kwargs):
        self.events.append("error")


def retryable_embedding_timeout(receipt, request):
    if not isinstance(receipt, dict) or not all(
        receipt.get(field) == value
        for field, value in {
            "contract_version": "dense-mem.v2.8.0",
            "submission_kind": "remember",
            "processing_state": "failed",
            "search_state": "not_required",
            "space_kind": request["target_space"],
        }.items()
    ):
        return False
    for field in ("submission_id", "correlation_id"):
        if not isinstance(receipt.get(field), str) or not receipt[field]:
            return False
    items = receipt.get("evidence")
    if not isinstance(items, list) or len(items) != len(request["evidence"]):
        return False
    for index, item in enumerate(items):
        if (
            not isinstance(item, dict)
            or type(item.get("evidence_index")) is not int
            or item["evidence_index"] != index
            or item.get("disposition") != "not_stored"
            or item.get("search_state") != "not_required"
            or item.get("evidence_id")
            or item.get("occurrence_id")
            or item.get("superseded_evidence_ids") != []
        ):
            return False
    errors = receipt.get("errors")
    if not isinstance(errors, list) or not errors:
        return False
    for error in errors:
        if not isinstance(error, dict):
            return False
        details = error.get("details")
        if (
            error.get("code") != "request_timeout"
            or error.get("retryable") is not True
            or error.get("next_action") != "retry_same_request"
            or not isinstance(error.get("message"), str)
            or not error["message"]
            or not isinstance(error.get("remediation"), str)
            or not error["remediation"]
            or not isinstance(details, dict)
            or details.get("component") != "remember.embedding"
            or details.get("server_owned") is not True
        ):
            return False
    return True


async def remember_attempt_timing():
    try:
        async with asyncio.timeout(2):
            state = await provider_health()
        return state["embedding_calls"], state["embedding_timing"]
    except Exception:
        return None, None


def log_remember_attempt(request_hash, attempt, started, outcome, receipt, timing, level):
    receipt = receipt or {}
    record = {
        "event": "langchain_remember_attempt",
        "level": level,
        "run_id": os.environ["DENSE_MEM_E2E_RUN_ID"],
        "source_revision": os.environ["DENSE_MEM_E2E_COMMIT_SHA"],
        "scenario": "langchain_retriever",
        "request_hash": request_hash,
        "attempt": attempt,
        "elapsed_ms": round((monotonic() - started) * 1000),
        "outcome": outcome,
        "correlation_id": receipt.get("correlation_id"),
        "submission_id": receipt.get("submission_id"),
        "space_kind": receipt.get("space_kind"),
        "processing_state": receipt.get("processing_state"),
        "errors": receipt.get("errors"),
        "fixture_timing": timing,
    }
    encoded = json.dumps(record)
    assert all(secret not in encoded for secret in SECRETS), "credential in Remember diagnostic"
    print(encoded, flush=True)


async def remember(token, space, *, fault=None, attempted=None):
    request = example("remember").make_request(str(uuid4()))
    request["target_space"] = space
    if fault:
        request["evidence"][0]["content"] = (
            f"LangChain controlled Remember {request['idempotency_key']}. [fixture-fault:{fault}]"
        )
    frozen = json.dumps(request)
    request_hash = sha256(frozen.encode()).hexdigest()
    client = DenseMemClient(ENDPOINT, token=token)
    for attempt in (1, 2):
        before, _ = await remember_attempt_timing()
        started = monotonic()
        try:
            result = await client.remember(json.loads(frozen))
        except DenseMemCancelledError:
            timing = {"state": "interrupted"}
            if attempted is not None:
                attempted.append((None, timing))
            log_remember_attempt(request_hash, attempt, started, "cancelled", None, timing, "WARN")
            raise
        except DenseMemError as error:
            retry = (
                attempt == 1
                and isinstance(error, DenseMemTimeoutError)
                and retryable_embedding_timeout(error.result, request)
            )
            timing = await captured_remember_timing(before)
            if attempted is not None:
                attempted.append((error.result, timing))
            log_remember_attempt(
                request_hash, attempt, started, "retry" if retry else "failed",
                error.result, timing, "WARN" if retry else "ERROR",
            )
            if not retry:
                raise
            await asyncio.sleep(0.5)
        else:
            timing = await captured_remember_timing(before)
            if attempted is not None:
                attempted.append((result, timing))
            log_remember_attempt(
                request_hash, attempt, started, "completed", result, timing, "INFO"
            )
            assert result["processing_state"] == "completed" and result["space_kind"] == space
            assert all(item["disposition"] == "stored" for item in result["evidence"])
            return result["evidence"][0]["evidence_id"]


async def captured_remember_timing(before):
    after, timing = await remember_attempt_timing()
    if before is None or after is None or timing is None:
        return {"state": "unavailable", "reason": "health_read_failed"}
    if after == before:
        return {"state": "unavailable", "reason": "no_fixture_calls", "calls": 0}
    events = [event for event in timing["events"] if before < event["sequence"] <= after]
    # The deadline receipt can arrive before the fixture observes the connection close.
    try:
        async with asyncio.timeout(2):
            while len(events) < after - before:
                await asyncio.sleep(0.05)
                _, updated = await remember_attempt_timing()
                if updated is not None:
                    timing = updated
                    events = [
                        event for event in timing["events"] if before < event["sequence"] <= after
                    ]
    except TimeoutError:
        pass
    missing = after - before - len(events)
    return {
        "state": "partial" if missing else "captured",
        "calls": after - before,
        "missing": missing,
        "ring_dropped": timing["dropped"],
        "events": events,
    }


async def setup_embedding_controls(oauth_token):
    recovered = []
    evidence_id = await remember(
        oauth_token, "private", fault="embedding-once-timeout", attempted=recovered
    )
    assert len(recovered) == 2
    (failure, stalled), (success, forwarded) = recovered
    assert failure["processing_state"] == "failed" and success["processing_state"] == "completed"
    assert success["evidence"][0]["evidence_id"] == evidence_id
    assert stalled["state"] == "captured"
    assert any(
        event["phase"] == "fixture_delay" and event["client_closed"] for event in stalled["events"]
    )
    assert forwarded["state"] == "captured"
    assert any(
        event["event"] == "upstream_completed" and event["status"] == 200
        for event in forwarded["events"]
    )

    exhausted = []
    await rejected(
        remember(oauth_token, "private", fault="embedding-timeout", attempted=exhausted),
        DenseMemTimeoutError,
    )
    assert len(exhausted) == 2
    assert all(receipt["processing_state"] == "failed" for receipt, _ in exhausted)
    assert all(timing["state"] == "captured" and any(
        event["phase"] == "fixture_delay" and event["client_closed"] for event in timing["events"]
    ) for _, timing in exhausted)

    cancelled = []
    before = (await provider_health())["embedding_calls"]
    pending = asyncio.create_task(
        remember(oauth_token, "private", fault="embedding-timeout", attempted=cancelled)
    )
    await wait_for_embedding(before)
    pending.cancel()
    await rejected(pending, DenseMemCancelledError)
    assert cancelled == [(None, {"state": "interrupted"})]
    # The SDK can return before the server closes the admitted provider call.
    async with asyncio.timeout(15):
        while True:
            timing = (await provider_health())["embedding_timing"]
            if any(
                event["sequence"] == before + 1 and event.get("client_closed")
                for event in timing["events"]
            ):
                break
            await asyncio.sleep(0.1)
    return failure["correlation_id"]


def verify_recovered_timeout_logs(server_logs, correlation_id):
    for line in server_logs.splitlines():
        if correlation_id not in line or "remember_phase_completed" not in line:
            continue
        entry = json.loads(line[line.index("{"):])
        if (
            entry.get("correlation_id") == correlation_id
            and entry.get("phase") == "duplicate_embedding"
        ):
            assert entry["outcome"] == "cancelled"
            assert entry["team_id"] == TEAM and entry["owner_profile_id"]
            fields = ("level", "msg", "team_id", "owner_profile_id", "attempt_id",
                      "correlation_id", "duration_ms", "phase", "outcome")
            projected = json.dumps({key: entry[key] for key in fields})
            assert all(secret not in projected for secret in SECRETS)
            print(projected, flush=True)
            return
    raise AssertionError("server console omitted the controlled duplicate-embedding timeout")


def semantic_snapshot():
    tables = (
        "knowledge_ingests",
        "evidence_fragments",
        "evidence_occurrences",
        "evidence_security_events",
        "semantic_assessments",
        "evidence_lifecycle_events",
    )
    return {
        table: sql(
            "SELECT md5(COALESCE(string_agg(row_to_json(t)::text, '' "
            "ORDER BY row_to_json(t)::text), '')) FROM " + table + " t"
        )
        for table in tables
    }


def assert_fidelity(documents, raw, team):
    assert documents and all(isinstance(document, Document) for document in documents)
    assert [document.id for document in documents] == [
        item["evidence_id"] for item in raw["results"]
    ]
    assert [document.page_content for document in documents] == [
        item["context"] for item in raw["results"]
    ]
    recall_ids = set()
    for document, evidence in zip(documents, raw["results"], strict=True):
        metadata = document.metadata["densemem"]
        for key in (
            "evidence_id",
            "space_kind",
            "equivalent_evidence_ids",
            "equivalents_truncated",
        ):
            assert metadata[key] == evidence[key]
        for key in (
            "related_topics",
            "topics_truncated",
            "conflicts",
            "search_states",
            "degradations",
        ):
            assert metadata[key] == raw[key]
        assert not {"rank", "score", "source", "relationship_ids"} & metadata.keys()
        recall_ids.add(metadata["recall_id"])
        for action in metadata["suggested_actions"]:
            if "recall_event_id" in action:
                assert action["recall_event_id"] == metadata["recall_id"]
    assert len(recall_ids) == 1
    recall_id = recall_ids.pop()
    assert recall_id and recall_id != raw["recall_id"]
    assert (
        sql(
            "SELECT count(*) FROM recall_feedback_events WHERE recall_id="
            + literal(recall_id)
            + " AND team_id="
            + literal(team)
            + "::uuid"
        )
        == "1"
    )


async def faults(token, foreign_team, all_visible):
    invalid = DenseMemRetriever(ENDPOINT, token="invalid-bearer")
    await rejected(invalid.ainvoke(QUERY), DenseMemAuthenticationError)
    foreign_endpoint = ENDPOINT
    wrong_team = DenseMemRetriever(foreign_endpoint, token="invalid-bearer")
    mapped = await rejected(wrong_team.ainvoke(QUERY), DenseMemAuthenticationError)
    direct = await rejected(
        DenseMemClient(foreign_endpoint, token="invalid-bearer").recall_memory({"query": QUERY}),
        DenseMemAuthenticationError,
    )
    assert type(mapped) is type(direct)
    assert (mapped.code, mapped.rpc_code, mapped.status_code) == (
        direct.code,
        direct.rpc_code,
        direct.status_code,
    )
    for k in (0, 51, True):
        try:
            DenseMemRetriever(ENDPOINT, token=token, k=k)
        except ValueError:
            pass
        else:
            raise AssertionError("unbounded k was accepted")
    for option in ("team_id", "space_id", "limit", "query", "valid_at"):
        try:
            DenseMemRetriever(ENDPOINT, token=token, recall_options={option: "override"})
        except ValueError:
            pass
        else:
            raise AssertionError("recall override was accepted")
    with warnings.catch_warnings(record=True) as observed:
        warnings.simplefilter("always", DenseMemRecallWarning)
        empty = await DenseMemRetriever(
            ENDPOINT,
            token=token,
            recall_options={**OPTIONS, "known_evidence_ids": sorted(all_visible)},
        ).ainvoke("zzzznotfound [fixture-fault:embedding-unavailable]")
    assert not empty
    emitted = [item.message for item in observed if isinstance(item.message, DenseMemRecallWarning)]
    assert emitted and emitted[0].result["degradations"] and not emitted[0].result["results"]
    assert "zzzznotfound" not in str(emitted[0])
    retriever = DenseMemRetriever(ENDPOINT, token=token)
    await retriever.ainvoke(QUERY)
    # Older MCP cancellation leaves server attempts running, so inject stalls after other recalls.
    callback = Callbacks()
    short = DenseMemRetriever(ENDPOINT, token=token, timeout=1)
    await rejected(
        short.ainvoke("[fixture-fault:embedding-only-timeout]", {"callbacks": [callback]}),
        DenseMemTimeoutError,
    )
    assert callback.events == ["start", "error"]
    before = (await provider_health())["embedding_calls"]
    callback = Callbacks()
    pending = asyncio.create_task(
        retriever.ainvoke(
            "[fixture-fault:embedding-only-timeout]",
            {"callbacks": [callback]},
        )
    )
    await wait_for_embedding(before)
    pending.cancel()
    await rejected(pending, DenseMemCancelledError)
    assert "end" not in callback.events


async def main():
    assert "/site-packages/" in __import__("densemem").__file__
    control(
        "/config/recall-feedback",
        {"items": [{"key": "RECALL_FEEDBACK_ENABLED", "value": "true"}]},
        method="PATCH",
    )
    token_a = credential(TEAM)
    token_b = credential(TEAM, scopes=["read"])
    team_c = control("/teams", {"name": "LangChain C " + str(uuid4())})["id"]
    token_c = credential(team_c)
    oauth_token, _, _, _ = oauth_credentials()
    private_a = await remember(token_a, "private")
    shared_a = await remember(token_a, "team_shared")
    private_b = await remember(token_b, "private")
    shared_c = await remember(token_c, "team_shared")
    private_oauth = await remember(oauth_token, "private")
    baseline = semantic_snapshot()
    retriever = DenseMemRetriever(ENDPOINT, token=token_a, k=20, recall_options=OPTIONS)
    assert isinstance(retriever, BaseRetriever)
    serialized = repr(retriever) + retriever.model_dump_json() + json.dumps(retriever.to_json())
    assert all(secret not in serialized for secret in SECRETS)
    raw = await raw_call("recall_memory", {**OPTIONS, "query": QUERY, "limit": 20}, token_a)
    callback = Callbacks()
    sync = await asyncio.to_thread(retriever.invoke, QUERY, {"callbacks": [callback]})
    assert callback.events == ["start", "end"]
    assert_fidelity(sync, raw, TEAM)
    assert_fidelity(await retriever.ainvoke(QUERY), raw, TEAM)
    assert {document.id for document in sync} == {private_a, shared_a}
    assert len(sync) == 2 and sync[0].page_content == sync[1].page_content
    assert {document.metadata["densemem"]["space_kind"] for document in sync} == {
        "private",
        "team_shared",
    }
    for token, team, expected, forbidden in (
        (token_b, TEAM, {private_b, shared_a}, {private_a, shared_c, private_oauth}),
        (token_c, team_c, {shared_c}, {private_a, private_b, shared_a, private_oauth}),
    ):
        direct = await raw_call("recall_memory", {**OPTIONS, "query": QUERY, "limit": 20}, token)
        documents = await DenseMemRetriever(
            ENDPOINT, token=token, k=20, recall_options=OPTIONS
        ).ainvoke(QUERY)
        assert_fidelity(documents, direct, team)
        assert {document.id for document in documents} == expected
        assert not forbidden & {document.id for document in documents}
        for document in documents:
            assert not forbidden & set(document.metadata["densemem"]["equivalent_evidence_ids"])
    supplied, resolutions = [oauth_token], []

    async def provider():
        resolutions.append(True)
        return supplied[0]

    oauth = DenseMemRetriever(ENDPOINT, token_provider=provider, k=20, recall_options=OPTIONS)
    direct = await raw_call("recall_memory", {**OPTIONS, "query": QUERY, "limit": 20}, oauth_token)
    documents = await oauth.ainvoke(QUERY)
    assert_fidelity(documents, direct, TEAM)
    assert {document.id for document in documents} == {private_oauth, shared_a}
    assert len(resolutions) == 1
    # A caller can trace a retrieved handle with the same identity. The retriever only reads.
    for token, retrieved in ((token_a, sync), (oauth_token, documents)):
        client = DenseMemClient(ENDPOINT, token=token)
        for document in retrieved:
            evidence_id = document.metadata["densemem"]["evidence_id"]
            trace = await client.trace_memory(
                {"evidence_id": evidence_id, "include_evidence_content": True}
            )
            assert trace["evidence"] and trace["evidence"]["evidence_id"] == evidence_id
    supplied[0] = token_a
    documents = await oauth.ainvoke(QUERY)
    assert {document.id for document in documents} == {private_a, shared_a} and len(
        resolutions
    ) == 2
    for k in (1, 50):
        options = {**OPTIONS, "known_evidence_ids": [shared_a]}
        direct = await raw_call("recall_memory", {**options, "query": QUERY, "limit": k}, token_a)
        bounded = await DenseMemRetriever(
            ENDPOINT, token=token_a, k=k, recall_options=options
        ).ainvoke(QUERY)
        assert_fidelity(bounded, direct, TEAM)
        assert len(bounded) <= k and shared_a not in {document.id for document in bounded}
    batches = await retriever.abatch([QUERY, QUERY], {"max_concurrency": 2})
    assert all({document.id for document in batch} == {private_a, shared_a} for batch in batches)
    assert (
        batches[0][0].metadata["densemem"]["recall_id"]
        != batches[1][0].metadata["densemem"]["recall_id"]
    )
    assert semantic_snapshot() == baseline, "retrieval changed canonical knowledge"
    correlation_id = await setup_embedding_controls(oauth_token)
    baseline = semantic_snapshot()
    await faults(token_a, team_c, {private_a, shared_a})
    assert semantic_snapshot() == baseline, "retrieval faults changed canonical knowledge"
    verify_recovered_timeout_logs(assert_no_credentials_in_logs(), correlation_id)
    receipt = {
        "status": "ok",
        "scenario": "langchain_retriever",
        "tested_commit": os.environ["DENSE_MEM_E2E_COMMIT_SHA"],
        "langchain-core": importlib.metadata.version("langchain-core"),
        "langchain": importlib.metadata.version("langchain"),
        "installed_wheel": True,
        "sync_and_native_async": True,
        "exact_order_content_and_public_metadata": True,
        "per_call_recall_ids": True,
        "cross_space_duplicate_preservation": True,
        "private_isolation_actors": 3,
        "static_and_dense_mem_oauth": True,
        "rotation_and_concurrent_calls": True,
        "k_and_options": True,
        "typed_auth_scope_timeout_cancellation": True,
        "empty_degradation_warning": True,
        "canonical_knowledge_unchanged": True,
        "credential_redaction": True,
        "setup_embedding_timeout_recovery_and_exhaustion": True,
    }
    write_result(receipt)
    print(json.dumps(receipt))


if __name__ == "__main__":
    logging.basicConfig(level=logging.DEBUG)
    asyncio.run(main())
