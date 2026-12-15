import asyncio
import json
import socket
import threading
import time
from contextlib import asynccontextmanager, contextmanager

import pytest
import uvicorn
from mcp.server.lowlevel import Server
from mcp.server.streamable_http_manager import StreamableHTTPSessionManager
from mcp.types import CallToolResult, TextContent, Tool
from starlette.applications import Starlette
from starlette.responses import JSONResponse, Response
from starlette.routing import Mount


@contextmanager
def _wire_server(*, stateless=True, json_response=True):
    state = {
        "requests": [],
        "headers": [],
        "http_methods": [],
        "calls": [],
        "called": threading.Event(),
        "result": {"processing_state": "completed"},
    }
    server = Server("densemem-client-test")

    @server.list_tools()
    async def tools():
        return [
            Tool(
                name=name,
                inputSchema={"type": "object"},
                outputSchema={"type": "object"},
            )
            for name in (
                "remember", "ingest_session", "recall_memory", "trace_memory",
                *state.get("extra_tools", []),
            )
        ]

    @server.call_tool()
    async def call(name, arguments):
        state["calls"].append((name, arguments))
        state["called"].set()
        context = server.request_context
        token = context.meta.progressToken if context.meta is not None else None
        if state.get("progress") and token is not None:
            for progress in (1.0, 2.0):
                await context.session.send_progress_notification(
                    token, progress, state.get("progress_total", 2.0), arguments.get("label", name),
                    related_request_id=str(context.request_id),
                )
                await asyncio.sleep(0.01)
        if state.get("delay"):
            await asyncio.sleep(state["delay"])
        result = (
            state["result_factory"](name, arguments)
            if "result_factory" in state
            else state["result"]
        )
        if state.get("handler"):
            result = await state["handler"](name, arguments)
        return CallToolResult(
            structuredContent=result,
            content=[TextContent(type="text", text=json.dumps(result))],
            isError=state.get("is_error", False),
        )

    manager = StreamableHTTPSessionManager(
        server, json_response=json_response, stateless=stateless
    )

    class Endpoint:
        async def __call__(self, scope, receive, send):
            headers = dict(scope["headers"])
            state["headers"].append(headers)
            state["http_methods"].append(scope["method"])
            access = state.get("access")
            if access and (
                headers.get(b"cf-access-client-id") != access[0].encode()
                or headers.get(b"cf-access-client-secret") != access[1].encode()
                or headers.get(b"authorization") not in state["bearers"]
            ):
                await JSONResponse(state.get("http_error", {"message": "Access denied"}), 403)(
                    scope, receive, send
                )
                return
            if state.get("status"):
                await JSONResponse(
                    state.get("http_error", {"error": "unauthorized"}),
                    state["status"],
                    headers=state.get("http_headers"),
                )(scope, receive, send)
                return
            if state.get("redirect"):
                await Response(status_code=307, headers={"Location": state["redirect"]})(
                    scope, receive, send
                )
                return
            if state.get("malformed"):
                await Response(b"invalid-json", media_type="application/json")(scope, receive, send)
                return
            body = b""
            while True:
                event = await receive()
                body += event.get("body", b"")
                if not event.get("more_body"):
                    break
            if body:
                headers = dict(scope["headers"])
                state["requests"].append((headers.get(b"authorization"), json.loads(body)))
                status = state.get("status_after_initialize")
                if isinstance(status, dict):
                    status = status.get(headers.get(b"authorization"))
                if status and json.loads(body).get("method") != "initialize":
                    await JSONResponse(
                        state["http_error"], status, headers=state.get("http_headers")
                    )(scope, receive, send)
                    return
            replayed = False

            async def replay():
                nonlocal replayed
                if not replayed:
                    replayed = True
                    return {"type": "http.request", "body": body}
                return await receive()

            await manager.handle_request(scope, replay, send)

    @asynccontextmanager
    async def lifespan(app):
        async with manager.run():
            yield

    app = Starlette(routes=[Mount("/mcp", app=Endpoint())], lifespan=lifespan)
    sock = socket.socket()
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    http = uvicorn.Server(uvicorn.Config(app, log_level="error", timeout_graceful_shutdown=0))
    thread = threading.Thread(target=lambda: http.run(sockets=[sock]), daemon=True)
    thread.start()
    deadline = time.monotonic() + 5
    while not http.started and time.monotonic() < deadline:
        time.sleep(0.01)
    assert http.started, "official SDK test server did not start"
    yield f"http://127.0.0.1:{port}/mcp/", state
    http.should_exit = True
    thread.join(timeout=5)
    assert not thread.is_alive(), "official SDK test server did not stop"


@pytest.fixture
def wire_server(request):
    with _wire_server(json_response=getattr(request, "param", True)) as server:
        yield server


@pytest.fixture
def second_wire_server():
    with _wire_server() as server:
        yield server


@pytest.fixture
def stateful_wire_server():
    with _wire_server(stateless=False) as server:
        yield server
