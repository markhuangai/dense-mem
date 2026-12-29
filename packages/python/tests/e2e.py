import asyncio
import copy
import importlib.util
import json
import logging
import os
from pathlib import Path
from uuid import uuid4

from e2e_cloudflare_access import verify_cloudflare_access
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

from densemem import (
    DenseMemAuthenticationError,
    DenseMemCancelledError,
    DenseMemClient,
    DenseMemError,
    DenseMemOperationError,
    DenseMemProtocolError,
    DenseMemTimeoutError,
    DenseMemTransportError,
    SyncDenseMemClient,
)
from densemem.requests import RetractEvidenceRequest


def example(name):
    path = Path(os.environ["DENSEMEM_E2E_EXAMPLES"]) / (name + ".py")
    spec = importlib.util.spec_from_file_location("example_" + name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def evidence_ids(result):
    if "events" in result:
        return [value for event in result["events"] for value in event["evidence_ids"]]
    return [item["evidence_id"] for item in result["evidence"] if item["disposition"] == "stored"]


async def rejected(call, cls=DenseMemError):
    try:
        await call
    except cls as error:
        assert all(token not in str(error) + repr(error) for token in SECRETS)
        return error
    raise AssertionError("expected typed Dense-Mem failure")


def no_canonical_write(key):
    assert (
        sql(
            "SELECT count(*) FROM evidence_fragments e JOIN knowledge_ingests i "
            "ON i.team_id=e.team_id AND i.ingest_id=e.ingest_id WHERE i.team_id="
            + literal(TEAM)
            + "::uuid "
            "AND i.idempotency_key=" + literal(key) + ";"
        )
        == "0"
    )


async def main():
    token_a, token_b = credential(TEAM), credential(TEAM)
    team_c = control("/teams", {"name": "Python C " + str(uuid4())})["id"]
    token_c = credential(team_c)
    shared = credential(TEAM)
    readonly = credential(TEAM, scopes=["read"])
    client = DenseMemClient(USER_URL + "/mcp", token=token_a)
    assert (await client.initialize()).serverInfo.name
    tools = {tool.name for tool in (await client.list_tools()).tools}
    assert {
        "remember", "ingest_session", "recall_memory", "trace_memory"
    } <= tools
    assert not {"correct_relationship", "query_graph", "list_dreams", "export_memory_pack"} & tools
    assert "get_submission_status" not in tools
    await verify_cloudflare_access(USER_URL + "/mcp", token_a, tools)
    for token in (shared, readonly):
        private_client = DenseMemClient(USER_URL + "/mcp", token=token)
        assert "ingest_session" in {t.name for t in (await private_client.list_tools()).tools}
        session_result = await private_client.ingest_session(
            example("session").make_request(str(uuid4()))
        )
        assert session_result["processing_state"] == "completed"
    await rejected(
        DenseMemClient(USER_URL + "/mcp", token="invalid-bearer").initialize(),
        DenseMemAuthenticationError,
    )
    result = await example("remember").run(client, str(uuid4()))
    assert result["processing_state"] == "completed" and evidence_ids(result)
    request = example("remember").make_request(str(uuid4()))
    original = copy.deepcopy(request)
    progress_count = 0
    last_progress = -1.0
    returned = False
    progress_ordered = True

    def display_progress(progress, total, message):
        nonlocal progress_count, last_progress, progress_ordered
        progress_ordered = progress_ordered and not returned and progress > last_progress
        progress_count += 1
        last_progress = progress

    retained = await client.remember(request, progress_callback=display_progress)
    returned = True
    assert progress_ordered and progress_count > 0
    assert retained["processing_state"] == "completed"
    assert request == original
    assert await raw_call("remember", request, token_a) == retained
    changed = copy.deepcopy(request)
    changed["evidence"][0]["metadata"]["revision"] = "changed"
    conflict = await rejected(client.remember(changed), DenseMemOperationError)
    assert conflict.code == "idempotency_conflict"
    assert await client.remember(request) == retained
    metadata_request = {
        "target_space": "private", "idempotency_key": str(uuid4()),
        "evidence": [{"content": "Python metadatacompass records the eastern archive.",
                      "metadata": {"project.id": "  Café 🧭  ", "region": "east"},
                      "force_insert": True}],
    }
    metadata_stored = await client.remember(metadata_request)
    matched = await client.recall_memory({
        "query": "metadatacompass",
        "metadata_filter": {"project.id": "  Café 🧭  ", "region": "east"},
    })
    assert any(item["evidence_id"] in evidence_ids(metadata_stored) for item in matched["results"])
    absent = await client.recall_memory({
        "query": "metadatacompass", "metadata_filter": {"region": "west"},
    })
    assert not absent["results"]
    await rejected(
        client.recall_memory({"query": "metadatacompass", "metadata_filter": {"region": 1}}),
        DenseMemProtocolError,
    )
    cutoff = "2000-01-01T00:00:00Z"
    historical = await client.recall_memory({"query": "metadatacompass", "known_at": cutoff})
    assert not historical["results"]
    for fields in ({"valid_at": None}, {"valid_at": cutoff, "known_at": cutoff}):
        error = await rejected(
            client.recall_memory({"query": "metadatacompass", **fields}), DenseMemProtocolError,
        )
        assert error.rpc_code == -32602 and error.result["code"] == "invalid_input"
        issue = error.result["issues"][0]
        assert (issue["path"], issue["code"]) == ("/valid_at", "valid_at_retired")
    missing = {"idempotency_key": str(uuid4()), "evidence": [{"content": "Ari uses Go."}]}
    await rejected(client.remember(missing), DenseMemProtocolError)
    no_canonical_write(missing["idempotency_key"])
    session_request = example("session").make_request(str(uuid4()))
    session_result = await example("session").run(client, session_request["idempotency_key"])
    assert evidence_ids(session_result) and session_result["search_state"] == "current"
    trace = await client.trace_memory({"evidence_id": evidence_ids(session_result)[0]})
    for evidence in trace["occurrences"]:
        provenance = evidence["session"]
        event = session_request["events"][0]
        assert (
            evidence["content"] == event["text"][provenance["span_start"] : provenance["span_end"]]
        )
        assert provenance["user_id"] == session_request["user_id"]
        assert provenance["occurred_at"] == event["occurred_at"]
    for foreign in (token_b, token_c):
        other = DenseMemClient(USER_URL + "/mcp", token=foreign)
        recall = await other.recall_memory({"query": "Ari Go", "limit": 20, "topic_limit": 0})
        assert not set(evidence_ids(session_result)) & {
            item["evidence_id"] for item in recall["results"]
        }
        await rejected(other.trace_memory({"evidence_id": evidence_ids(session_result)[0]}))
    changed = copy.deepcopy(session_request)
    changed["idempotency_key"] = str(uuid4())
    changed["events"][0]["text"] = "Ari uses Rust."
    error = await rejected(client.ingest_session(changed), DenseMemOperationError)
    assert error.reason_code == "session_event_conflict"
    empty = example("session").make_request(str(uuid4()))
    empty["session_id"] = str(uuid4())
    empty["events"][0]["text"] = "Thanks. Let's continue."
    empty_result = await client.ingest_session(empty)
    assert empty_result["search_state"] == "not_required" and not evidence_ids(empty_result)
    assert empty_result["memory_outcome"] == "no_memory"
    failed = example("session").make_request(str(uuid4()))
    failed["session_id"] = str(uuid4())
    failed["events"][0]["text"] = "Ari uses Java. [fixture-fault:assessment-malformed]"
    error = await rejected(client.ingest_session(failed), DenseMemOperationError)
    assert error.submission_id and error.result["events"][0]["evidence_ids"] == []
    assert error.code == "provider_response_invalid" and error.next_action == "retry_same_request"
    overlapping = copy.deepcopy(failed)
    overlapping["idempotency_key"] = str(uuid4())
    overlap = await rejected(client.ingest_session(overlapping), DenseMemOperationError)
    assert overlap.reason_code == "session_event_retry_required"
    await session_recovery(client)
    for field, value in (("relationships", []), ("entities", []), ("values", [])):
        retired = example("remember").make_request(str(uuid4()))
        retired[field] = value
        before = await provider_health()
        await rejected(client.remember(retired), DenseMemProtocolError)
        no_canonical_write(retired["idempotency_key"])
        assert await provider_health() == before
    await rate_limit_hint()
    await cancellation_and_timeout(client)
    oauth, profile_key, oauth_owner, credential_owner = oauth_credentials()
    count = 0

    async def provider():
        nonlocal count
        count += 1
        return oauth

    signed = DenseMemClient(USER_URL + "/mcp", token_provider=provider)
    assert "ingest_session" in {t.name for t in (await signed.list_tools()).tools}
    assert count == 1
    signed_result = await example("remember").run(signed, str(uuid4()))
    assert signed_result["processing_state"] == "completed"
    oauth_session = example("session").make_request(str(uuid4()))
    oauth_session["session_id"] = str(uuid4())
    oauth_private = await signed.ingest_session(oauth_session)
    assert oauth_private["processing_state"] == "completed" and evidence_ids(oauth_private)
    assert await signed.ingest_session(oauth_session) == oauth_private
    profile = DenseMemClient(USER_URL + "/mcp", token=profile_key)
    assert "ingest_session" in {t.name for t in (await profile.list_tools()).tools}
    profile_session = example("session").make_request(str(uuid4()))
    profile_session["session_id"] = str(uuid4())
    profile_private = await profile.ingest_session(profile_session)
    assert profile_private["processing_state"] == "completed" and evidence_ids(profile_private)
    assert await profile.ingest_session(profile_session) == profile_private
    for receipt, owner in ((oauth_private, oauth_owner), (profile_private, credential_owner)):
        assert (
            sql(
                "SELECT owner_profile_id::text FROM session_submissions WHERE submission_id="
                + literal(receipt["submission_id"])
                + "::uuid;"
            )
            == owner
        )
        for foreign in (token_b, token_c):
            await rejected(
                DenseMemClient(USER_URL + "/mcp", token=foreign).trace_memory(
                    {"evidence_id": evidence_ids(receipt)[0]}
                )
            )
    await rejected(signed.trace_memory({"evidence_id": evidence_ids(profile_private)[0]}))
    await rejected(profile.trace_memory({"evidence_id": evidence_ids(oauth_private)[0]}))
    assert sql(
        "SELECT count(DISTINCT space_id) FROM session_submissions WHERE submission_id IN ("
        + literal(oauth_private["submission_id"]) + "::uuid,"
        + literal(profile_private["submission_id"]) + "::uuid);"
    ) == "2"
    await rejected(
        DenseMemClient(USER_URL + "/mcp", token=oauth + ".bad").initialize(),
        DenseMemAuthenticationError,
    )
    for request in ({"query": "Ari Go", "limit": 5, "topic_limit": 1},):
        mapped = await client.recall_memory(request)
        raw = await raw_call("recall_memory", request, token_a)
        for name in (
            "results",
            "related_topics",
            "topics_truncated",
            "conflicts",
            "search_states",
            "degradations",
        ):
            assert mapped[name] == raw[name], "client changed recall field " + name
    sync = SyncDenseMemClient(USER_URL + "/mcp", token=token_a)
    assert (await asyncio.to_thread(sync.initialize)).serverInfo.name
    assert await asyncio.to_thread(
        sync.remember, request := example("remember").make_request(str(uuid4()))
    ) == await client.remember(request)
    await retract_owned_evidence(client, sync, evidence_ids(result), token_b, token_c)
    assert_no_credentials_in_logs()
    receipt = {
        "status": "ok",
        "scenario": "python_client",
        "tested_commit": os.environ["DENSE_MEM_E2E_COMMIT_SHA"],
        "installed_wheel": True,
        "static_and_dense_mem_oauth": True,
        "profile_bound_api_credential": True,
        "semantic_owner_aliases_preserved": True,
        "private_isolation_actors": 3,
        "terminal_results": True,
        "per_tool_progress_before_receipt": True,
        "unchanged_replay": True,
        "unfinished_session_recovery": True,
        "exact_provenance": True,
        "cancellation_and_timeout": True,
        "credential_redaction": True,
        "typed_rate_limit_delay": True,
        "fidelity": True,
        "cloudflare_access_service_auth": True,
        "owner_scoped_evidence_retraction": True,
        "retraction_replay_and_recall_exclusion": True,
        "correlated_retraction_failure_diagnostic": True,
    }
    write_result(receipt)
    print(json.dumps(receipt))


async def rate_limit_hint():
    token = credential(TEAM, scopes=["read"], rate_limit=1)
    client = DenseMemClient(USER_URL + "/mcp", token=token, timeout=5)
    async with asyncio.timeout(15):
        for _ in range(4):
            try:
                await client.initialize()
            except DenseMemTransportError as error:
                assert error.status_code == 429
                assert type(error.retry_after_seconds) is int and error.retry_after_seconds >= 0
                assert error.correlation_id
                diagnostic = sql(
                    "SELECT metadata FROM audit_log WHERE operation='RATE_LIMITED' "
                    "AND correlation_id=" + literal(error.correlation_id)
                    + " ORDER BY timestamp DESC LIMIT 1"
                )
                assert diagnostic, "rate limit audit event missing"
                metadata = json.loads(diagnostic)
                assert metadata["route_path"] == "/mcp" and metadata["limit"] == 1
                assert type(metadata["reset_at"]) is int and metadata["reset_at"] > 0
                return
    raise AssertionError("dedicated credential did not reach its rate limit")


async def wait_for_embedding(before):
    async with asyncio.timeout(20):
        for _ in range(200):
            if (await provider_health())["embedding_calls"] > before:
                return
            await asyncio.sleep(0.1)
    raise AssertionError("Controlled embedding phase was not reached")


async def wait_for_failure(query):
    async with asyncio.timeout(20):
        for _ in range(200):
            value = sql(query)
            if value:
                receipt = json.loads(value)
                assert receipt["processing_state"] == "failed"
                assert receipt["errors"][0]["code"] == "request_timeout", receipt["errors"]
                assert receipt["errors"][0]["retryable"] is True
                assert receipt["errors"][0]["next_action"] == "retry_same_request"
                return receipt
            await asyncio.sleep(0.1)
    raise AssertionError("Controlled provider deadline did not produce a failed receipt")


async def session_recovery(client):
    request = example("session").make_request(str(uuid4()))
    request["session_id"] = str(uuid4())
    request["events"][0]["text"] = (
        "Ari uses Elixir. [fixture-fault:embedding-session-cancel]"
    )
    before = (await provider_health())["embedding_calls"]
    pending = asyncio.create_task(client.ingest_session(request))
    await wait_for_embedding(before)
    pending.cancel()
    error = await rejected(pending, DenseMemCancelledError)
    assert error.submission_id is None
    selector = (
        "team_id="
        + literal(TEAM)
        + "::uuid AND idempotency_key="
        + literal(request["idempotency_key"])
    )
    failed = await wait_for_failure(
        "SELECT result FROM session_submissions WHERE "
        + selector
        + " AND result->>'processing_state'='failed'"
    )
    submission = sql("SELECT submission_id FROM session_submissions WHERE " + selector)
    assert failed["submission_id"] == submission
    evidence_count = (
        "SELECT count(*) FROM evidence_fragments WHERE team_id="
        + literal(TEAM)
        + "::uuid AND ingest_id="
        + literal(submission)
        + "::uuid"
    )
    assert sql(evidence_count) == "0"
    overlapping = copy.deepcopy(request)
    overlapping["idempotency_key"] = str(uuid4())
    conflict = await rejected(client.ingest_session(overlapping), DenseMemOperationError)
    assert conflict.reason_code == "session_event_retry_required"
    recovered = await client.ingest_session(request)
    assert recovered["processing_state"] == "completed" and evidence_ids(recovered)
    assert recovered["submission_id"] == submission
    assert recovered["accepted_event_count"] == 1 and recovered["duplicate_event_count"] == 0
    count = len(recovered["events"][0]["evidence_ids"])
    assert count > 0 and sql(evidence_count) == str(count)
    assert await client.ingest_session(request) == recovered
    assert sql(evidence_count) == str(count)
    assert sql("SELECT count(*) FROM session_submissions WHERE " + selector) == "1"
    assert (
        sql(
            "SELECT count(*) FROM session_events WHERE team_id="
            + literal(TEAM)
            + "::uuid AND submission_id="
            + literal(submission)
            + "::uuid"
        )
        == "1"
    )


async def cancellation_and_timeout(client):
    request = example("remember").make_request(str(uuid4()))
    request["evidence"][0]["content"] += " [fixture-fault:embedding-cancel]"
    before = (await provider_health())["embedding_calls"]
    pending = asyncio.create_task(client.remember(request))
    await wait_for_embedding(before)
    pending.cancel()
    cancelled = await rejected(pending, DenseMemCancelledError)
    assert cancelled.submission_id is None
    await wait_for_failure(
        "SELECT public_result FROM remember_attempts WHERE team_id="
        + literal(TEAM)
        + "::uuid AND idempotency_key="
        + literal(request["idempotency_key"])
        + " AND outcome='failed' ORDER BY created_at DESC LIMIT 1"
    )
    no_canonical_write(request["idempotency_key"])
    assert (await client.remember(request))["processing_state"] == "completed"
    timed = example("remember").make_request(str(uuid4()))
    timed["evidence"][0]["content"] += " [fixture-fault:embedding-only-timeout]"
    short = DenseMemClient(USER_URL + "/mcp", token=SECRETS[1], timeout=5)
    error = await rejected(short.remember(timed), DenseMemTimeoutError)
    assert error.submission_id is None
    no_canonical_write(timed["idempotency_key"])
    server_error = await rejected(client.remember(timed), DenseMemTimeoutError)
    assert server_error.submission_id and server_error.code == "request_timeout"


async def retract_owned_evidence(client, sync, ids, token_b, token_c):
    assert ids
    query = {"query": "Dense-Mem durable memory PostgreSQL", "limit": 50, "topic_limit": 0}

    def recalled_ids(result):
        return {evidence_id for item in result["results"]
                for evidence_id in [item["evidence_id"], *item["equivalent_evidence_ids"]]}

    assert set(ids) <= recalled_ids(await client.recall_memory(query))
    request: RetractEvidenceRequest = {
        "evidence_ids": ids,
        "reason": "Disposable Python integration evidence has completed its consumers.",
        "idempotency_key": str(uuid4()),
    }
    for foreign in (token_b, token_c):
        other = DenseMemClient(USER_URL + "/mcp", token=foreign)
        denied = await rejected(other.retract_evidence(request), DenseMemOperationError)
        assert denied.code == "invalid_input" and denied.reason_code == "reference_not_found"
        assert denied.correlation_id and not denied.retryable
    original = copy.deepcopy(request)
    result = await client.retract_evidence(request)
    assert request == original
    assert result["processing_state"] == "completed" and result["decision_id"]
    assert set(result["retracted_evidence_ids"]) == set(ids)
    assert await asyncio.to_thread(sync.retract_evidence, request) == result
    assert not set(ids) & recalled_ids(await client.recall_memory(query))
    traced = await client.trace_memory({"evidence_id": ids[0]})
    assert traced["occurrences"] and traced["lifecycle"]
    changed = copy.deepcopy(request)
    changed["reason"] = "A distinct retraction reason with the same retained key."
    conflict = await rejected(client.retract_evidence(changed), DenseMemOperationError)
    assert conflict.code == "conflict" and conflict.reason_code == "idempotency_conflict"
    assert conflict.correlation_id and not conflict.retryable
    failure_message = conflict.result["message"]
    assert failure_message == "evidence lifecycle conflict" and len(failure_message) <= 512
    for _ in range(20):
        logged = sql(
            "SELECT count(*) FROM operation_logs WHERE message='mcp: tool invocation failed' "
            "AND attrs->>'tool'='retract_evidence' AND correlation_id="
            + literal(conflict.correlation_id)
            + " AND attrs->>'error'=" + literal(failure_message)
        )
        if int(logged) > 0:
            return
        await asyncio.sleep(0.25)
    raise AssertionError("correlated retraction failure diagnostic missing")


if __name__ == "__main__":
    logging.basicConfig(level=logging.DEBUG)
    asyncio.run(main())
