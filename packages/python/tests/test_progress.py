import asyncio
import logging

import pytest

from densemem import (
    DenseMemCancelledError,
    DenseMemClient,
    DenseMemOperationError,
    DenseMemTimeoutError,
    SyncDenseMemClient,
)

pytestmark = pytest.mark.parametrize("wire_server", [False], indirect=True)
TOOLS = ("remember", "ingest_session", "recall_memory", "trace_memory")


@pytest.mark.parametrize("method", TOOLS)
@pytest.mark.parametrize("async_observer", [False, True])
async def test_progress_precedes_unchanged_terminal_receipt(wire_server, method, async_observer):
    endpoint, state = wire_server
    state["progress"] = True
    events = []

    def display(progress, total, message):
        events.append((progress, total, message))

    async def async_display(progress, total, message):
        await asyncio.sleep(0)
        display(progress, total, message)

    request = {"label": "operation", "idempotency_key": "retained"}
    result = await getattr(DenseMemClient(endpoint, token="token"), method)(
        request, progress_callback=async_display if async_observer else display
    )
    assert events == [(1.0, 2.0, "operation"), (2.0, 2.0, "operation")]
    events.append("terminal")
    assert result == state["result"] and state["calls"] == [(method, request)]
    tool = next(body for _, body in state["requests"] if body["method"] == "tools/call")
    assert tool["params"]["arguments"] == request
    assert tool["params"]["_meta"]["progressToken"] == tool["id"]
    await asyncio.sleep(0)
    assert events[-1] == "terminal"


@pytest.mark.parametrize("method", TOOLS)
async def test_omitted_callback_sends_no_progress_token(wire_server, method):
    endpoint, state = wire_server
    state["progress"] = True
    assert await getattr(DenseMemClient(endpoint, token="token"), method)({}) == state["result"]
    tool = next(body for _, body in state["requests"] if body["method"] == "tools/call")
    assert "progressToken" not in tool["params"].get("_meta", {})
    assert tool["params"]["arguments"] == {}


@pytest.mark.parametrize("method", TOOLS)
@pytest.mark.parametrize("async_observer", [False, True])
def test_sync_tools_support_both_observer_kinds(wire_server, method, async_observer):
    endpoint, state = wire_server
    state["progress"] = True
    updates = []

    def display(progress, total, message):
        updates.append(progress)

    async def async_display(progress, total, message):
        await asyncio.sleep(0)
        display(progress, total, message)

    result = getattr(SyncDenseMemClient(endpoint, token="token"), method)(
        {}, progress_callback=async_display if async_observer else display
    )
    assert updates == [1.0, 2.0] and result == state["result"]


async def test_interleaved_operations_keep_progress_and_credentials_separate(wire_server):
    endpoint, state = wire_server
    state["progress"] = True
    updates = {"first": [], "second": []}
    count = 0

    async def provider():
        nonlocal count
        count += 1
        return f"credential-{count}"

    client = DenseMemClient(endpoint, token_provider=provider)

    async def operation(label):
        def display(progress, total, message):
            updates[label].append((progress, message))
        return await client.remember({"label": label}, progress_callback=display)

    results = await asyncio.gather(operation("first"), operation("second"))
    assert results == [state["result"], state["result"]]
    assert count == 2
    assert updates == {label: [(1.0, label), (2.0, label)] for label in updates}
    tools = [(auth, body) for auth, body in state["requests"] if body["method"] == "tools/call"]
    assert len(tools) == 2 and len({auth for auth, _ in tools}) == 2


@pytest.mark.parametrize("failed_receipt", [False, True])
@pytest.mark.parametrize("async_observer", [False, True])
async def test_observer_failure_warns_once_without_content_or_receipt_change(
    wire_server, caplog, failed_receipt, async_observer
):
    endpoint, state = wire_server
    credential = "synthetic-observer-secret"
    progress_text = "private-progress-text"
    state.update(progress=True, is_error=failed_receipt)
    if failed_receipt:
        state["result"] = {"processing_state": "failed", "errors": [{"code": "busy"}]}
    calls = 0

    def display(progress, total, message):
        nonlocal calls
        calls += 1
        raise ValueError(credential + progress_text)

    async def async_display(progress, total, message):
        await asyncio.sleep(0)
        display(progress, total, message)

    observer = async_display if async_observer else display
    with caplog.at_level(logging.WARNING):
        client = DenseMemClient(endpoint, token=credential)
        if failed_receipt:
            with pytest.raises(DenseMemOperationError) as raised:
                await client.remember({"label": progress_text}, progress_callback=observer)
            assert raised.value.result == state["result"]
        else:
            assert await client.remember(
                {"label": progress_text}, progress_callback=observer
            ) == state["result"]
    records = [record for record in caplog.records if record.name == "densemem.client"]
    assert calls == 1 and len(records) == 1
    assert records[0].getMessage() == "progress_observer_failed operation=remember"
    assert records[0].exc_info is None
    assert credential not in caplog.text and progress_text not in caplog.text
    assert len(state["calls"]) == 1


async def test_waiting_observer_is_within_operation_deadline(wire_server):
    endpoint, state = wire_server
    state["progress"] = True
    entered = asyncio.Event()

    async def display(progress, total, message):
        entered.set()
        await asyncio.Event().wait()

    with pytest.raises(DenseMemTimeoutError):
        await DenseMemClient(endpoint, token="token", timeout=0.5).remember(
            {}, progress_callback=display
        )
    assert entered.is_set() and len(state["calls"]) == 1


async def test_caller_cancellation_interrupts_waiting_observer(wire_server):
    endpoint, state = wire_server
    state["progress"] = True
    entered = asyncio.Event()

    async def display(progress, total, message):
        entered.set()
        await asyncio.Event().wait()

    pending = asyncio.create_task(DenseMemClient(endpoint, token="token").remember(
        {}, progress_callback=display
    ))
    await asyncio.wait_for(entered.wait(), 3)
    pending.cancel()
    with pytest.raises(DenseMemCancelledError):
        await pending
    assert len(state["calls"]) == 1


async def test_progress_preserves_absent_total_and_message(wire_server):
    endpoint, state = wire_server
    state.update(progress=True, progress_total=None)
    updates = []

    def display(progress, total, message):
        updates.append((progress, total, message))

    assert await DenseMemClient(endpoint, token="token").remember(
        {"label": None}, progress_callback=display
    ) == state["result"]
    assert updates == [(1.0, None, None), (2.0, None, None)]
