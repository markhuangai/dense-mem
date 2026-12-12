import asyncio
import copy
import logging
from datetime import UTC, datetime, timedelta
from email.utils import format_datetime

import pytest

from densemem import (
    CloudflareAccess,
    DenseMemAuthenticationError,
    DenseMemCancelledError,
    DenseMemClient,
    DenseMemOperationError,
    DenseMemProtocolError,
    DenseMemTimeoutError,
    DenseMemTransportError,
    SyncDenseMemClient,
)


@pytest.mark.parametrize("kwargs", [{}, {"token": "x", "token_provider": lambda: "x"}])
def test_authentication_is_exclusive(kwargs):
    with pytest.raises(ValueError, match="exactly one"):
        DenseMemClient("http://localhost/mcp", **kwargs)


@pytest.mark.parametrize("timeout", [0, -1, float("nan"), float("inf")])
def test_timeout_is_bounded(timeout):
    with pytest.raises(ValueError, match="positive and finite"):
        DenseMemClient("http://localhost/mcp", token="x", timeout=timeout)


@pytest.mark.parametrize(
    "endpoint",
    ["file:///tmp/mcp", "http://secret@localhost/mcp", "http://localhost/mcp?token=secret"],
)
def test_url_cannot_carry_credentials(endpoint):
    with pytest.raises(ValueError):
        DenseMemClient(endpoint, token="x")


async def test_evidence_only_sdk_discovery_and_every_method_preserve_payload_and_result(
    wire_server,
):
    endpoint, state = wire_server
    client = DenseMemClient(endpoint, token="static-secret")
    initialized = await client.initialize()
    assert initialized.serverInfo.name == "densemem-client-test"
    assert {t.name for t in (await client.list_tools()).tools} == {
        "remember",
        "ingest_session",
        "recall_memory",
        "trace_memory",
    }
    response = {
        "processing_state": "completed",
        "search_state": "not_required",
        "contract_version": "dense-mem.v2.8.0",
        "evidence": [{"evidence_id": "stored", "disposition": "stored"}],
        "results": [{"context": " café 🧭\n", "equivalent_evidence_ids": ["B", "A"]}],
        "conflicts": [{"positions": ["second", "first"]}],
        "related_topics": [{
            "topic_id": "topic", "name": "Languages", "description": "Tools",
            "eligible_evidence_count": 2, "rank": 1,
        }],
        "topics_truncated": False,
        "degradations": [{"code": "optional_context_omitted"}],
        "warnings": ["context omitted"],
        "session": {"event_id": "immutable"},
    }
    state["result"] = response
    request = {
        "idempotency_key": "retained",
        "evidence": [
            {"content": " exact \n🧭", "metadata": {"nested": [False, None, 0], "revision": "1"}}
        ],
    }
    original = copy.deepcopy(request)
    for method in (
        client.remember,
        client.ingest_session,
        client.recall_memory,
        client.trace_memory,
    ):
        assert await method(request) == response
    assert all(args == original for _, args in state["calls"])
    assert request == original
    assert len(state["calls"]) == 4
    assert all(auth == b"Bearer static-secret" for auth, _ in state["requests"])


async def test_provider_is_once_per_operation_and_rotation_is_caller_owned(wire_server):
    endpoint, state = wire_server
    count = 0

    async def provider():
        nonlocal count
        count += 1
        return f"access-token-{count}"

    client = DenseMemClient(endpoint, token_provider=provider)
    await client.list_tools()
    first = len(state["requests"])
    await client.remember({"idempotency_key": "retained"})
    assert count == 2
    assert all(auth == b"Bearer access-token-1" for auth, _ in state["requests"][:first])
    assert all(auth == b"Bearer access-token-2" for auth, _ in state["requests"][first:])


async def test_evidence_only_request_is_snapshotted_before_credential_await(wire_server):
    endpoint, state = wire_server
    started, release = asyncio.Event(), asyncio.Event()

    async def provider():
        started.set()
        await release.wait()
        return "token"

    request = {"idempotency_key": "retained", "metadata": {"revision": 1}}
    original = copy.deepcopy(request)
    pending = asyncio.create_task(
        DenseMemClient(endpoint, token_provider=provider).remember(request)
    )
    await started.wait()
    request["metadata"]["revision"] = 2
    release.set()
    await pending
    assert state["calls"][0][1] == original


async def test_evidence_only_failed_receipt_preserves_identifiers_and_actionable_fields(
    wire_server,
):
    endpoint, state = wire_server
    state["result"] = {
        "processing_state": "failed",
        "submission_id": "server-receipt",
        "correlation_id": "corr",
        "errors": [
            {
                "code": "provider_unavailable",
                "reason_code": "provider_busy",
                "message": "Provider unavailable",
                "retryable": True,
                "next_action": "retry_same_request",
                "remediation": "Resend the same request.",
            }
        ],
    }
    state["is_error"] = True
    with pytest.raises(DenseMemOperationError) as raised:
        await DenseMemClient(endpoint, token="token").remember({"idempotency_key": "retained"})
    error = raised.value
    assert error.result == state["result"]
    assert (error.submission_id, error.correlation_id, error.code) == (
        "server-receipt",
        "corr",
        "provider_unavailable",
    )
    assert error.retryable and error.next_action == "retry_same_request"
    assert error.reason_code == "provider_busy"
    assert len(state["calls"]) == 1


@pytest.mark.parametrize(
    "code,error_type",
    [("request_timeout", DenseMemTimeoutError), ("request_cancelled", DenseMemCancelledError)],
)
async def test_server_deadline_or_cancellation_preserves_receipt(wire_server, code, error_type):
    endpoint, state = wire_server
    state["is_error"] = True
    state["result"] = {
        "processing_state": "failed",
        "submission_id": "returned-receipt",
        "correlation_id": "returned-correlation",
        "errors": [
            {
                "code": code,
                "message": "Request stopped",
                "retryable": True,
                "next_action": "retry_same_request",
                "remediation": "Replay unchanged.",
            }
        ],
    }
    with pytest.raises(error_type) as raised:
        await DenseMemClient(endpoint, token="token").remember({})
    assert raised.value.submission_id == "returned-receipt"
    assert raised.value.result == state["result"]


@pytest.mark.parametrize("status", [401, 403, 404, 429, 503])
async def test_http_auth_errors_are_typed_and_do_not_leak(wire_server, caplog, status):
    endpoint, state = wire_server
    state["status"] = status
    caplog.set_level(logging.DEBUG)
    secret = "private-static-token-sentinel"
    state["http_error"] = {
        "code": "expired_token" if status == 401 else "request_rejected",
        "reason_code": "expired_credential",
        "message": "Use a fresh access token.",
        "retryable": False,
        "next_action": "refresh_credentials",
        "remediation": "Acquire a new access token and resubmit.",
        "details": [],
    }
    state["http_headers"] = {"X-Correlation-ID": "returned-http-correlation"}
    cls = DenseMemAuthenticationError if status in (401, 403) else DenseMemTransportError
    with pytest.raises(cls) as raised:
        await DenseMemClient(endpoint, token=secret).initialize()
    assert raised.value.status_code == status
    assert raised.value.submission_id is None
    assert raised.value.result == {
        **state["http_error"],
        "correlation_id": "returned-http-correlation",
    }
    assert raised.value.code == state["http_error"]["code"]
    assert raised.value.reason_code == "expired_credential"
    assert raised.value.next_action == "refresh_credentials"
    assert raised.value.remediation == state["http_error"]["remediation"]
    assert raised.value.retryable is False
    assert raised.value.correlation_id == "returned-http-correlation"
    assert secret not in repr(raised.value) + caplog.text


@pytest.mark.parametrize("status", [401, 403, 404, 429, 503])
async def test_http_errors_after_initialization_preserve_status_and_guidance(wire_server, status):
    endpoint, state = wire_server
    state["status_after_initialize"] = status
    state["http_error"] = {
        "code": "expired_token" if status == 401 else "request_rejected",
        "message": "Request rejected after initialization",
        "next_action": "refresh_credentials",
        "remediation": "Acquire a new credential.",
        "retryable": False,
    }
    state["http_headers"] = {"X-Correlation-ID": "late-http-correlation"}
    cls = DenseMemAuthenticationError if status in (401, 403) else DenseMemTransportError
    with pytest.raises(cls) as raised:
        await DenseMemClient(endpoint, token="token", timeout=3).remember(
            {"idempotency_key": "retained"}
        )
    assert raised.value.status_code == status
    assert raised.value.result == {**state["http_error"], "correlation_id": "late-http-correlation"}
    assert raised.value.submission_id is None
    assert not state["calls"]


async def test_concurrent_http_failures_stay_with_their_operation(wire_server):
    endpoint, state = wire_server
    state["status_after_initialize"] = {b"Bearer token-1": 401, b"Bearer token-2": 503}
    state["http_error"] = {"code": "request_rejected", "message": "Request rejected"}
    count = 0

    async def provider():
        nonlocal count
        count += 1
        return f"token-{count}"

    client = DenseMemClient(endpoint, token_provider=provider, timeout=3)
    first, second = await asyncio.gather(
        client.remember({"idempotency_key": "first"}),
        client.remember({"idempotency_key": "second"}),
        return_exceptions=True,
    )
    assert isinstance(first, DenseMemAuthenticationError) and first.status_code == 401
    assert isinstance(second, DenseMemTransportError) and second.status_code == 503
    assert first.result == second.result == state["http_error"]
    assert count == 2 and not state["calls"]


async def test_provider_exception_is_sanitized_and_has_no_recovery(wire_server, caplog):
    endpoint, state = wire_server

    async def provider():
        raise RuntimeError("private-access-token-sentinel")

    with pytest.raises(DenseMemAuthenticationError) as raised:
        await DenseMemClient(endpoint, token_provider=provider).initialize()
    assert "private-access-token-sentinel" not in repr(raised.value) + caplog.text
    assert not state["requests"]


async def test_sdk_debug_messages_redact_only_the_operation_credential(wire_server, caplog):
    endpoint, state = wire_server
    secret = "private-echoed-credential-sentinel"
    state["is_error"] = True
    state["result"] = {"code": "invalid_request", "message": "Rejected " + secret}
    caplog.set_level(logging.DEBUG)
    with pytest.raises(DenseMemOperationError) as raised:
        await DenseMemClient(endpoint, token=secret).remember({"diagnostic": secret})
    assert secret not in str(raised.value) + repr(raised.value) + caplog.text
    assert "[REDACTED]" in caplog.text
    logging.getLogger("mcp.client.streamable_http").debug("Outside operation: %s", secret)
    assert "Outside operation: " + secret in caplog.text


async def test_malformed_response_fails_without_retry(wire_server):
    endpoint, state = wire_server
    state["malformed"] = True
    with pytest.raises(DenseMemProtocolError):
        await DenseMemClient(endpoint, token="token", timeout=2).initialize()


async def test_cross_origin_redirect_is_not_followed(wire_server, second_wire_server):
    endpoint, state = wire_server
    destination, destination_state = second_wire_server
    state["redirect"] = destination
    with pytest.raises(DenseMemTransportError):
        await DenseMemClient(endpoint, token="token").initialize()
    assert destination_state["headers"] == []


async def test_evidence_only_timeout_closes_sdk_tasks_and_preserves_unknown_receipt(wire_server):
    endpoint, state = wire_server
    state["delay"] = 10
    baseline = set(asyncio.all_tasks())
    with pytest.raises(DenseMemTimeoutError) as raised:
        await DenseMemClient(endpoint, token="token", timeout=0.3).remember(
            {"idempotency_key": "one"}
        )
    assert raised.value.submission_id is None
    assert raised.value.result is None
    assert len(state["calls"]) == 1
    assert set(asyncio.all_tasks()) == baseline


async def test_evidence_only_cancellation_closes_sdk_tasks(wire_server):
    endpoint, state = wire_server
    state["delay"] = 10
    baseline = set(asyncio.all_tasks())
    pending = asyncio.create_task(DenseMemClient(endpoint, token="token").remember({}))
    assert await asyncio.to_thread(state["called"].wait, 5)
    pending.cancel()
    with pytest.raises(DenseMemCancelledError):
        await pending
    assert set(asyncio.all_tasks()) == baseline
    assert len(state["calls"]) == 1


async def test_sync_rejects_nested_event_loop(wire_server):
    endpoint, state = wire_server
    with pytest.raises(RuntimeError, match="event loop"):
        SyncDenseMemClient(endpoint, token="token").initialize()
    assert not state["requests"]


def test_sync_uses_the_same_sdk_transport(wire_server):
    endpoint, state = wire_server
    client = SyncDenseMemClient(endpoint, token="token")
    assert client.initialize().serverInfo.name == "densemem-client-test"
    assert len(client.list_tools().tools) == 4
    assert client.remember({"idempotency_key": "retained"}) == state["result"]


async def test_evidence_only_retired_contract_preserves_original_outcome(wire_server):
    endpoint, state = wire_server
    result = {
        "contract_version": "dense-mem.v2.8.0",
        "submission_id": "original-submission",
        "processing_state": "failed",
        "original_contract_version": "dense-mem.v2.7.0",
        "memory_outcome": "retired_contract",
        "retired_payload": True,
        "errors": [{"code": "retired_contract", "message": "Use a new v2.8.0 request.",
                    "retryable": False, "next_action": "new_request"}],
    }
    state.update(result=result, is_error=True)
    with pytest.raises(DenseMemOperationError) as raised:
        await DenseMemClient(endpoint, token="key").ingest_session({"idempotency_key": "old"})
    assert raised.value.result == result
    assert raised.value.submission_id == "original-submission"
    assert len(state["calls"]) == 1


@pytest.mark.parametrize("value", ["", "space value", "line\nbreak", "a/b", "a=b", "é", None])
def test_cloudflare_access_validates_without_disclosing_values(value):
    with pytest.raises(ValueError) as raised:
        CloudflareAccess(client_id="fixture-id", client_secret=value)
    assert str(raised.value) == "Cloudflare Access credentials must be nonempty HTTP tokens"


def test_cloudflare_access_is_immutable_and_safe_to_repr():
    from dataclasses import FrozenInstanceError

    access = CloudflareAccess(client_id="fixture-id", client_secret="fixture-secret")
    assert repr(access) == "CloudflareAccess()"
    with pytest.raises(FrozenInstanceError):
        access.client_id = "Authorization"
    with pytest.raises(TypeError):
        CloudflareAccess(client_id="id", client_secret="secret", Authorization="other")


@pytest.mark.parametrize("host", ["memory.example.com", "192.0.2.1", "localhost"])
def test_cloudflare_access_rejects_plaintext_without_a_loopback_ip(host):
    access = CloudflareAccess(client_id="fixture-id", client_secret="fixture-secret")
    with pytest.raises(ValueError, match="Cloudflare Access requires HTTPS"):
        DenseMemClient(f"http://{host}/mcp", token="fixture-bearer", cloudflare_access=access)


async def test_cloudflare_access_revalidates_changed_endpoint_before_loading_credentials():
    access = CloudflareAccess(client_id="fixture-id", client_secret="fixture-secret")

    async def provider():
        raise AssertionError("Access endpoint validation must precede credential retrieval")

    client = DenseMemClient(
        "https://memory.example.com/mcp", token_provider=provider, cloudflare_access=access
    )
    client.endpoint = "http://memory.example.com/mcp"
    with pytest.raises(ValueError, match="Cloudflare Access requires HTTPS"):
        await client.initialize()


def access_client(endpoint, state, *, suffix="one", **kwargs):
    access = CloudflareAccess(client_id="edge-id-" + suffix, client_secret="edge-secret-" + suffix)
    state["access"] = (access.client_id, access.client_secret)
    state["bearers"] = {b"Bearer densemem-bearer"}
    return DenseMemClient(endpoint, token="densemem-bearer", cloudflare_access=access, **kwargs)


async def test_cloudflare_access_loopback_bypasses_proxy_and_preserves_success(
    wire_server, second_wire_server, monkeypatch
):
    endpoint, state = wire_server
    proxy, proxy_state = second_wire_server
    monkeypatch.setenv("http_proxy", proxy)
    monkeypatch.delenv("NO_PROXY", raising=False)
    monkeypatch.delenv("no_proxy", raising=False)
    client = access_client(endpoint, state)
    state["result"] = {"context": "edge-secret-one", "client_secret": "legitimate Evidence"}
    assert await client.remember({}) == state["result"]
    assert proxy_state["http_methods"] == []
    assert {item[1]["method"] for item in state["requests"]} >= {
        "initialize", "notifications/initialized", "tools/call"
    }
    assert all(headers[b"cf-access-client-id"] == b"edge-id-one" for headers in state["headers"])
    assert all(headers[b"cf-access-client-secret"] == b"edge-secret-one"
               for headers in state["headers"])
    assert all(headers[b"authorization"] == b"Bearer densemem-bearer"
               for headers in state["headers"])


def test_cloudflare_access_sync_uses_same_transport(wire_server):
    endpoint, state = wire_server
    access_client(endpoint, state)
    client = SyncDenseMemClient(
        endpoint, token="densemem-bearer", cloudflare_access=CloudflareAccess(
            client_id="edge-id-one", client_secret="edge-secret-one"
        )
    )
    assert len(client.list_tools().tools) == 4


async def test_cloudflare_access_missing_pair_is_typed_403_without_fallback(wire_server):
    endpoint, state = wire_server
    access_client(endpoint, state)
    with pytest.raises(DenseMemAuthenticationError) as raised:
        await DenseMemClient(endpoint, token="densemem-bearer").initialize()
    assert raised.value.status_code == 403
    assert state["calls"] == []
    assert len(state["headers"]) == 1


async def test_cloudflare_access_failure_fields_and_sdk_logs_are_operation_local(
    wire_server, second_wire_server, caplog
):
    caplog.set_level(logging.DEBUG)
    async def reject(server, suffix):
        endpoint, state = server
        client = access_client(endpoint, state, suffix=suffix)
        state["status_after_initialize"] = 403
        state["http_error"] = {
            "message": "Rejected edge-id-" + suffix + " edge-secret-" + suffix + " densemem-bearer",
            "details": [{"echo": "edge-secret-" + suffix}],
            "correlation_id": "fixture-correlation-" + suffix,
            "remediation": "Keep this unaffected advice",
            "client_secret": "unrelated diagnostic",
        }
        with pytest.raises(DenseMemAuthenticationError) as raised:
            await client.remember({"edge": "edge-secret-" + suffix})
        error = raised.value
        assert error.correlation_id == "fixture-correlation-" + suffix
        assert error.remediation == "Keep this unaffected advice"
        assert error.result["client_secret"] == "unrelated diagnostic"
        assert error.result["details"] == [{"echo": "[REDACTED]"}]
        assert "edge-secret-" + suffix not in repr(error.result) + str(error)
        assert "edge-id-" + suffix not in repr(error.result) + str(error)
        assert "densemem-bearer" not in repr(error.result) + str(error)
    await asyncio.gather(reject(wire_server, "one"), reject(second_wire_server, "two"))
    assert all(value not in caplog.text for value in (
        "edge-id-one", "edge-id-two", "edge-secret-one", "edge-secret-two", "densemem-bearer"
    ))
    logging.getLogger("mcp.client.streamable_http").debug("Outside operation edge-secret-one")
    assert "Outside operation edge-secret-one" in caplog.text


async def test_cloudflare_access_redirect_does_not_reach_second_origin(
    wire_server, second_wire_server
):
    endpoint, state = wire_server
    other_endpoint, other_state = second_wire_server
    client = access_client(endpoint, state)
    state["redirect"] = other_endpoint
    with pytest.raises(DenseMemTransportError):
        await client.initialize()
    assert other_state["headers"] == []


@pytest.mark.parametrize("depth", [10, 600])
@pytest.mark.parametrize("container", ["dict", "list"])
async def test_cloudflare_access_deep_http_errors_remain_typed_and_redacted(
    wire_server, depth, container
):
    endpoint, state = wire_server
    client = access_client(endpoint, state)
    credentials = ("edge-id-one", "edge-secret-one", "densemem-bearer")
    nested = {"echo": " ".join(credentials), "safe": "retain this diagnostic"}
    for _ in range(depth):
        nested = {"nested": nested} if container == "dict" else [nested]
    state.update(status=403, http_error={
        "message": "Denied", "correlation_id": "deep-denial", "details": nested,
    })
    with pytest.raises(DenseMemAuthenticationError) as raised:
        await client.initialize()
    error = raised.value
    assert error.status_code == 403
    assert error.correlation_id == "deep-denial"
    redacted = error.result["details"]
    for _ in range(depth):
        redacted = redacted["nested"] if container == "dict" else redacted[0]
    assert redacted == {
        "echo": "[REDACTED] [REDACTED] [REDACTED]", "safe": "retain this diagnostic",
    }


@pytest.mark.parametrize("status", [401, 403, 429, 503])
async def test_cloudflare_access_http_error_has_no_credential_bearing_exception_context(
    wire_server, status
):
    endpoint, state = wire_server
    client = access_client(endpoint, state)
    state.update(status=status, http_error={"message": "Denied"}, http_headers={
        "Retry-After": "12", "X-Correlation-ID": "safe-denial",
    })
    error_class = DenseMemAuthenticationError if status in (401, 403) else DenseMemTransportError
    with pytest.raises(error_class) as raised:
        await client.initialize()
    error = raised.value
    assert error.status_code == status
    assert error.correlation_id == "safe-denial"
    assert error.retry_after_seconds == (12 if status in (429, 503) else None)
    assert error.__context__ is None
    assert error.__cause__ is None


async def test_cloudflare_access_keeps_bearer_provider_rotation_separate(wire_server):
    endpoint, state = wire_server
    access_client(endpoint, state)
    state["bearers"] = {b"Bearer user-one", b"Bearer user-two"}
    tokens = iter(("user-one", "user-two"))

    async def provider():
        return next(tokens)

    client = DenseMemClient(endpoint, token_provider=provider, cloudflare_access=CloudflareAccess(
        client_id="edge-id-one", client_secret="edge-secret-one"
    ))
    await client.list_tools()
    before = len(state["headers"])
    await client.list_tools()
    assert all(item[b"authorization"] == b"Bearer user-one" for item in state["headers"][:before])
    assert all(item[b"authorization"] == b"Bearer user-two" for item in state["headers"][before:])


@pytest.mark.parametrize("code,error_type", [
    ("request_cancelled", DenseMemCancelledError),
    ("request_timeout", DenseMemTimeoutError),
    ("provider_failed", DenseMemOperationError),
])
async def test_cloudflare_access_failed_receipt_redacts_configured_values_only(
    wire_server, code, error_type, caplog
):
    endpoint, state = wire_server
    client = access_client(endpoint, state)
    caplog.set_level(logging.DEBUG)
    credentials = ("edge-id-one", "edge-secret-one", "densemem-bearer")
    diagnostic = "cloudflare-active-log-witness " + " ".join(credentials)
    state["result"] = {
        "processing_state": "failed", "correlation_id": "fixture-correlation",
        "errors": [{"code": code, "message": "edge-id-one edge-secret-one densemem-bearer"}],
        "unrelated": "edge-secret-two", "client_secret": "ordinary field",
    }
    state["is_error"] = True
    with pytest.raises(error_type) as raised:
        await client.remember({"diagnostic": diagnostic})
    sdk_messages = [
        record.getMessage() for record in caplog.records
        if record.name == "mcp.client.streamable_http"
        and record.getMessage().startswith("Sending client message:")
        and "cloudflare-active-log-witness" in record.getMessage()
    ]
    assert len(sdk_messages) == 1
    assert "cloudflare-active-log-witness [REDACTED] [REDACTED] [REDACTED]" in sdk_messages[0]
    assert all(credential not in caplog.text for credential in credentials)
    assert state["calls"][0] == ("remember", {"diagnostic": diagnostic})
    assert raised.value.correlation_id == "fixture-correlation"
    assert raised.value.result["unrelated"] == "edge-secret-two"
    assert raised.value.result["client_secret"] == "ordinary field"
    assert raised.value.result["errors"][0] == {
        "code": code, "message": "[REDACTED] [REDACTED] [REDACTED]"
    }
    logging.getLogger("mcp.client.streamable_http").debug(
        "Outside operation: %s", " ".join(credentials)
    )
    assert "Outside operation: " + " ".join(credentials) in caplog.text


@pytest.mark.parametrize("token", ["token", "id"])
async def test_without_cloudflare_access_retains_exact_server_error_fields(wire_server, token):
    endpoint, state = wire_server
    state["status"] = 401
    state["http_error"] = {
        "code": "expired_token", "reason_code": "expired_token",
        "message": "Obtain a new token", "submission_id": "server-id",
        "correlation_id": "correlation-id", "details": [{"token": "token"}],
    }
    with pytest.raises(DenseMemAuthenticationError) as raised:
        await DenseMemClient(endpoint, token=token).initialize()
    assert raised.value.result == state["http_error"]
    assert raised.value.reason_code == "expired_token"
    assert raised.value.submission_id == "server-id"


async def test_cloudflare_access_never_rewrites_error_protocol_keys(wire_server):
    endpoint, state = wire_server
    state["status"] = 403
    state["http_error"] = {"message": "Rejected id secret", "submission_id": "receipt"}
    with pytest.raises(DenseMemAuthenticationError) as raised:
        await DenseMemClient(endpoint, token="bearer", cloudflare_access=CloudflareAccess(
            client_id="id", client_secret="secret"
        )).initialize()
    assert raised.value.submission_id == "receipt"
    assert raised.value.result == {
        "message": "Rejected [REDACTED] [REDACTED]", "submission_id": "receipt"
    }


async def test_cloudflare_access_is_present_on_stateful_cleanup(stateful_wire_server):
    endpoint, state = stateful_wire_server
    client = access_client(endpoint, state)
    assert len((await client.list_tools()).tools) == 4
    assert "DELETE" in state["http_methods"]
    assert all(item[b"cf-access-client-id"] == b"edge-id-one" for item in state["headers"])
    assert all(item[b"cf-access-client-secret"] == b"edge-secret-one" for item in state["headers"])
    assert all(item[b"authorization"] == b"Bearer densemem-bearer" for item in state["headers"])


async def test_cloudflare_access_omits_credential_named_gateway_entries_without_collisions(
    wire_server,
):
    endpoint, state = wire_server
    access = CloudflareAccess(
        client_id="fixture-edge-client-id", client_secret="fixture-edge-client-secret"
    )
    state["status"] = 403
    state["http_error"] = {
        "message": "denied",
        "failed_clients": {
            access.client_id: "denied",
            "prefix-" + access.client_secret: {"reason": "denied"},
            "fixture-densemem-bearer": "denied",
            "[REDACTED]": "keep this unrelated entry",
            "safe-client": {"reason": "retain this diagnostic"},
        },
        "correlation_id": "fixture-correlation",
    }
    with pytest.raises(DenseMemAuthenticationError) as raised:
        await DenseMemClient(
            endpoint, token="fixture-densemem-bearer", cloudflare_access=access
        ).initialize()
    assert raised.value.status_code == 403
    assert raised.value.correlation_id == "fixture-correlation"
    assert raised.value.result == {
        "message": "denied",
        "failed_clients": {
            "[REDACTED]": "keep this unrelated entry",
            "safe-client": {"reason": "retain this diagnostic"},
        },
        "correlation_id": "fixture-correlation",
    }
    assert all(credential not in repr(raised.value.result) for credential in (
        access.client_id, access.client_secret, "fixture-densemem-bearer"
    ))


@pytest.mark.parametrize("status", [429, 503])
async def test_cloudflare_access_preserves_retry_hint_and_redacts_error_credentials(
    wire_server, status, caplog
):
    endpoint, state = wire_server
    client = access_client(endpoint, state)
    caplog.set_level(logging.DEBUG)
    credentials = ("edge-id-one", "edge-secret-one", "densemem-bearer")
    state.update(
        status_after_initialize=status,
        http_error={"code": "busy", "message": " ".join(credentials), "retryable": False},
        http_headers={"Retry-After": "12", "X-Correlation-ID": "retry-correlation"},
    )
    with pytest.raises(DenseMemTransportError) as raised:
        await client.remember({})
    error = raised.value
    assert error.status_code == status
    assert error.retry_after_seconds == 12
    assert not error.retryable
    assert error.result == {
        "code": "busy", "message": "[REDACTED] [REDACTED] [REDACTED]",
        "retryable": False, "correlation_id": "retry-correlation",
    }
    assert all(credential not in str(error) + repr(error.result) + caplog.text
               for credential in credentials)
    assert not state["calls"]
    assert sum(request["method"] == "initialize" for _, request in state["requests"]) == 1


async def test_recall_metadata_request_typing_and_wire_payload(wire_server):
    from typing import get_type_hints

    from densemem import RecallRequest

    assert get_type_hints(RecallRequest)["metadata_filter"] == dict[str, str]
    endpoint, state = wire_server
    state["result"] = {"results": [], "related_topics": [], "topics_truncated": False}
    request: RecallRequest = {
        "query": "needle",
        "metadata_filter": {"π.dot/[]": "  Café 🧭  ", "": ""},
    }
    original = copy.deepcopy(request)
    client = DenseMemClient(endpoint, token="synthetic-token")
    assert await client.recall_memory(request) == state["result"]
    assert state["calls"] == [("recall_memory", original)]
    assert request == original


@pytest.mark.parametrize("status", [429, 503])
@pytest.mark.parametrize(
    "hint,expected",
    [("12", 12), ("0", 0), ("+4", None), ("-1", None), ("1.5", None),
     ("²", None), ("invalid", None), (None, None), ("9" * 5000, None)],
)
async def test_http_retry_after_hint_is_typed_and_preserves_receipt(
    wire_server, status, hint, expected
):
    endpoint, state = wire_server
    state["status_after_initialize"] = status
    state["http_error"] = {"code": "busy", "message": "Try later", "retryable": False}
    state["http_headers"] = {"X-Correlation-ID": "retry-correlation"}
    if hint is not None:
        state["http_headers"]["Retry-After"] = hint
    with pytest.raises(DenseMemTransportError) as raised:
        await DenseMemClient(endpoint, token="token", timeout=3).remember({})
    error = raised.value
    assert error.retry_after_seconds == expected
    assert error.retry_after_seconds is None or type(error.retry_after_seconds) is int
    assert error.status_code == status and not error.retryable
    assert error.correlation_id == "retry-correlation"
    assert error.result == {**state["http_error"], "correlation_id": "retry-correlation"}
    assert not state["calls"]
    assert sum(request["method"] == "initialize" for _, request in state["requests"]) == 1


@pytest.mark.parametrize("offset", [-60, 60])
async def test_http_retry_after_date_rounds_up_in_utc(wire_server, offset):
    endpoint, state = wire_server
    deadline = (datetime.now(UTC) + timedelta(seconds=offset)).replace(microsecond=0)
    state.update(status=503, http_headers={"Retry-After": format_datetime(deadline, usegmt=True)})
    before = datetime.now(UTC)
    with pytest.raises(DenseMemTransportError) as raised:
        await DenseMemClient(endpoint, token="token").initialize()
    after = datetime.now(UTC)
    delay = raised.value.retry_after_seconds
    assert type(delay) is int
    assert max(0, (deadline - after).total_seconds()) <= delay
    assert delay < max(0, (deadline - before).total_seconds()) + 1


@pytest.mark.parametrize("status,hint,expected", [(429, "5", 5), (503, "0", 0),
    (503, "invalid", 7), (429, None, 7), (400, "5", 7)])
async def test_http_retry_after_prefers_eligible_header_over_structured_fallback(
    wire_server, status, hint, expected
):
    endpoint, state = wire_server
    receipt = {"errors": [{"code": "busy", "retry_after_seconds": 7}]}
    state.update(status=status, http_error=receipt,
                 http_headers={} if hint is None else {"Retry-After": hint})
    with pytest.raises(DenseMemTransportError) as raised:
        await DenseMemClient(endpoint, token="token").initialize()
    assert raised.value.retry_after_seconds == expected
    assert raised.value.result == receipt


@pytest.mark.parametrize("value,expected", [(0, 0), (8, 8), (True, None),
    (-1, None), ("8", None), (1.5, None), (None, None)])
async def test_tool_retry_after_uses_primary_public_error_without_retry(
    wire_server, value, expected
):
    endpoint, state = wire_server
    receipt = {"processing_state": "failed", "correlation_id": "tool-correlation",
               "errors": [{"code": "busy", "retry_after_seconds": value},
                          {"retry_after_seconds": 99}]}
    state.update(result=receipt, is_error=True)
    with pytest.raises(DenseMemOperationError) as raised:
        await DenseMemClient(endpoint, token="token").remember({})
    assert raised.value.retry_after_seconds == expected
    assert raised.value.result == receipt
    assert raised.value.correlation_id == "tool-correlation"
    assert len(state["calls"]) == 1


def test_sync_retry_after_uses_shared_transport(wire_server):
    endpoint, state = wire_server
    state.update(status=429, http_headers={"Retry-After": "0"})
    with pytest.raises(DenseMemTransportError) as raised:
        SyncDenseMemClient(endpoint, token="token").initialize()
    assert raised.value.retry_after_seconds == 0


@pytest.mark.parametrize("status", [400, 401, 403, 500])
async def test_retry_after_header_is_ignored_on_unrelated_status(wire_server, status):
    endpoint, state = wire_server
    state.update(status=status, http_headers={"Retry-After": "12"})
    cls = DenseMemAuthenticationError if status in (401, 403) else DenseMemTransportError
    with pytest.raises(cls) as raised:
        await DenseMemClient(endpoint, token="token").initialize()
    assert raised.value.retry_after_seconds is None
    assert raised.value.status_code == status


@pytest.mark.parametrize(
    "hint,expected",
    [
        ("Sun, 06 Nov 1994 08:49:37 GMT", 0),
        ("Sun, 06 Nov 0050 08:49:37 GMT", 0),
        ("Sunday, 06-Nov-94 08:49:37 GMT", 0),
        ("Sun Nov  6 08:49:37 1994", 0),
        ("Sun Nov  6 08:49:37 0050", 0),
        ("Wed, 21 Oct 2026 07:28:00 GMT junk", None),
        ("Wed, 21 Oct 2026 07:28:00 GMT, 30", None),
        ("30, 40", None),
        ("Sun, 06 Nov 1994 08:49:37 GMT, Sun, 06 Nov 1994 08:49:37 GMT", None),
        ("Sun, 06 Xxx 1994 08:49:37 GMT", None),
        ("Sun, 06 Nov 1994 08:49:37 UTC", None),
    ],
)
async def test_http_retry_after_date_shape_rejects_trailing_and_combined_values(
    wire_server, hint, expected
):
    endpoint, state = wire_server
    state.update(status=503, http_headers={"Retry-After": hint})
    with pytest.raises(DenseMemTransportError) as raised:
        await DenseMemClient(endpoint, token="token").initialize()
    assert raised.value.retry_after_seconds == expected


async def test_http_retry_after_rfc850_uses_rolling_fifty_year_window(wire_server):
    endpoint, state = wire_server
    now = datetime.now(UTC)
    deadline = datetime(now.year + 49, 1, 1, tzinfo=UTC)
    # Format from the locale-independent IMF date rather than localized strftime labels.
    imf = format_datetime(deadline, usegmt=True)
    weekday = {"Mon": "Monday", "Tue": "Tuesday", "Wed": "Wednesday", "Thu": "Thursday",
               "Fri": "Friday", "Sat": "Saturday", "Sun": "Sunday"}[imf[:3]]
    hint = f"{weekday}, {imf[5:7]}-{imf[8:11]}-{imf[14:16]} {imf[17:]}"
    state.update(status=503, http_headers={"Retry-After": hint})
    before = datetime.now(UTC)
    with pytest.raises(DenseMemTransportError) as raised:
        await DenseMemClient(endpoint, token="token").initialize()
    after = datetime.now(UTC)
    delay = raised.value.retry_after_seconds
    assert type(delay) is int
    assert (deadline - after).total_seconds() <= delay < (deadline - before).total_seconds() + 1
