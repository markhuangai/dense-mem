import asyncio
import copy

import pytest

from densemem import (
    DenseMemCancelledError,
    DenseMemClient,
    DenseMemOperationError,
    DenseMemTimeoutError,
    RetractEvidenceRequest,
    RetractEvidenceResult,
    SyncDenseMemClient,
)


def retraction() -> RetractEvidenceRequest:
    return {
        "evidence_ids": ["22222222-2222-4222-8222-222222222222",
                         "11111111-1111-4111-8111-111111111111"],
        "reason": "  Wrong attribution. café 🧭\n",
        "idempotency_key": "caller-retained-retraction",
    }


def receipt() -> RetractEvidenceResult:
    return {
        "decision_id": "server-decision",
        "processing_state": "completed",
        "retracted_evidence_ids": ["11111111-1111-4111-8111-111111111111",
                                  "22222222-2222-4222-8222-222222222222"],
    }


@pytest.mark.parametrize("sync", [False, True])
async def test_retract_evidence_preserves_exact_request_and_terminal_result(wire_server, sync):
    endpoint, state = wire_server
    state.update(extra_tools=["retract_evidence"], result=receipt())
    request = retraction()
    original = copy.deepcopy(request)
    if sync:
        result = await asyncio.to_thread(
            SyncDenseMemClient(endpoint, token="token").retract_evidence, request
        )
    else:
        result = await DenseMemClient(endpoint, token="token").retract_evidence(request)
    assert result == receipt() and request == original
    assert state["calls"] == [("retract_evidence", original)]
    tools = [body for _, body in state["requests"] if body["method"] == "tools/call"]
    assert len(tools) == 1
    assert tools[0]["params"]["name"] == "retract_evidence"
    assert tools[0]["params"]["arguments"] == original
    assert len([body for _, body in state["requests"] if body["method"] == "tools/list"]) == 1


@pytest.mark.parametrize("sync", [False, True])
async def test_retract_evidence_preserves_public_failure_without_replay(wire_server, sync):
    endpoint, state = wire_server
    result = {
        "code": "invalid_input", "reason_code": "reference_not_found",
        "message": "Evidence not found", "retryable": False,
        "next_action": "refresh_state", "remediation": "Use a current authorized reference.",
        "correlation_id": "retraction-correlation",
    }
    state.update(extra_tools=["retract_evidence"], result=result, is_error=True)
    request = retraction()
    with pytest.raises(DenseMemOperationError) as raised:
        if sync:
            await asyncio.to_thread(
                SyncDenseMemClient(endpoint, token="token").retract_evidence, request
            )
        else:
            await DenseMemClient(endpoint, token="token").retract_evidence(request)
    assert raised.value.result == result
    assert raised.value.code == "invalid_input"
    assert raised.value.reason_code == "reference_not_found"
    assert raised.value.correlation_id == "retraction-correlation"
    assert not raised.value.retryable
    assert state["calls"] == [("retract_evidence", request)]


async def test_retract_evidence_snapshots_request_before_credential_await(wire_server):
    endpoint, state = wire_server
    state.update(extra_tools=["retract_evidence"], result=receipt())
    entered, release = asyncio.Event(), asyncio.Event()

    async def provider():
        entered.set()
        await release.wait()
        return "token"

    request = retraction()
    original = copy.deepcopy(request)
    pending = asyncio.create_task(
        DenseMemClient(endpoint, token_provider=provider).retract_evidence(request)
    )
    await entered.wait()
    request["reason"] = "changed"
    request["evidence_ids"].reverse()
    release.set()
    assert await pending == receipt()
    assert state["calls"] == [("retract_evidence", original)]


@pytest.mark.parametrize("sync", [False, True])
async def test_retract_evidence_timeout_does_not_invent_receipt_or_replay(wire_server, sync):
    endpoint, state = wire_server
    state.update(extra_tools=["retract_evidence"], result=receipt(), delay=10)
    request = retraction()
    with pytest.raises(DenseMemTimeoutError) as raised:
        if sync:
            await asyncio.to_thread(
                SyncDenseMemClient(endpoint, token="token", timeout=0.3).retract_evidence, request
            )
        else:
            await DenseMemClient(endpoint, token="token", timeout=0.3).retract_evidence(request)
    assert raised.value.result is None and raised.value.submission_id is None
    assert state["calls"] == [("retract_evidence", request)]


async def test_retract_evidence_cancellation_does_not_invent_receipt_or_replay(wire_server):
    endpoint, state = wire_server
    state.update(extra_tools=["retract_evidence"], result=receipt(), delay=10)
    request = retraction()
    pending = asyncio.create_task(
        DenseMemClient(endpoint, token="token").retract_evidence(request)
    )
    assert await asyncio.to_thread(state["called"].wait, 5)
    pending.cancel()
    with pytest.raises(DenseMemCancelledError) as raised:
        await pending
    assert raised.value.result is None
    assert state["calls"] == [("retract_evidence", request)]
