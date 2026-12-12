import asyncio
import copy
import inspect
import json
import logging
import math
import re
import traceback
from collections.abc import Awaitable, Callable, Coroutine, Iterable
from contextvars import ContextVar
from dataclasses import dataclass, field
from datetime import UTC, datetime
from email.utils import parsedate_to_datetime
from ipaddress import ip_address
from typing import Any, Protocol, TypeVar, cast
from urllib.parse import urlsplit

import httpx
from mcp import ClientSession
from mcp.client.streamable_http import streamable_http_client
from mcp.shared.exceptions import McpError
from mcp.types import InitializeResult, JSONRPCMessage, ListToolsResult
from pydantic import ValidationError

from .errors import (
    DenseMemAuthenticationError,
    DenseMemCancelledError,
    DenseMemError,
    DenseMemOperationError,
    DenseMemProtocolError,
    DenseMemTimeoutError,
    DenseMemTransportError,
)
from .requests import (
    RecallRequest,
    RememberRequest,
    RetractEvidenceRequest,
    SessionRequest,
    TraceRequest,
)
from .results import (
    EvidenceResult,
    PublicError,
    RecallEvidence,
    RecallResult,
    RelatedTopic,
    RememberResult,
    RetractEvidenceResult,
    SessionEventResult,
    SessionResult,
    TraceResult,
)

ProgressCallback = Callable[[float, float | None, str | None], Awaitable[None] | None]


@dataclass(frozen=True, kw_only=True)
class CloudflareAccess:
    """Static Cloudflare Access Service Auth credentials, separate from Dense-Mem auth."""

    client_id: str = field(repr=False)
    client_secret: str = field(repr=False)

    def __post_init__(self) -> None:
        for value in (self.client_id, self.client_secret):
            if not isinstance(value, str) or not re.fullmatch(
                r"[!#$%&'*+.^_`|~0-9A-Za-z-]+", value
            ):
                raise ValueError("Cloudflare Access credentials must be nonempty HTTP tokens")


def _cloudflare_access_uses_loopback_http(endpoint: str) -> bool:
    url = httpx.URL(endpoint)
    if url.scheme == "https":
        return False
    if url.scheme == "http":
        try:
            loopback = ip_address(url.host).is_loopback
        except ValueError:
            loopback = False
        if loopback:
            return True
    raise ValueError("Cloudflare Access requires HTTPS or an HTTP loopback IP address")


_operation_credentials: ContextVar[tuple[str, ...]] = ContextVar(
    "densemem_operation_credentials", default=()
)


def _redact_text(text: str, credentials: tuple[str, ...]) -> str:
    for credential in sorted(credentials, key=len, reverse=True):
        text = text.replace(credential, "[REDACTED]")
    return text


_PROTOCOL_FIELD_NAMES: frozenset[str] = frozenset({
    name
    for result in (
        PublicError, EvidenceResult, RememberResult, SessionEventResult, SessionResult,
        RecallEvidence, RelatedTopic, RecallResult, TraceResult, RetractEvidenceResult,
    )
    for name in result.__annotations__
})


def _redact_fields(value: Any, credentials: tuple[str, ...]) -> Any:
    if not credentials:
        return value
    if isinstance(value, str):
        return _redact_text(value, credentials)
    if not isinstance(value, (dict, list)):
        return value
    redacted: Any = {} if isinstance(value, dict) else []
    pending = [(value, redacted)]
    while pending:
        source, target = pending.pop()
        mapping = isinstance(source, dict)
        entries: Iterable[tuple[Any, Any]] = (
            source.items() if isinstance(source, dict) else enumerate(source)
        )
        for key, item in entries:
            # Preserve protocol names; omit tainted dynamic names to avoid redaction collisions.
            if mapping and key not in _PROTOCOL_FIELD_NAMES and any(
                credential in key for credential in credentials
            ):
                continue
            child: Any
            if isinstance(item, (dict, list)):
                child = {} if isinstance(item, dict) else []
                pending.append((item, child))
            else:
                child = _redact_text(item, credentials) if isinstance(item, str) else item
            if mapping:
                target[key] = child
            else:
                target.append(child)
    return redacted


class _CredentialFilter(logging.Filter):
    def filter(self, record: logging.LogRecord) -> bool:
        credentials = _operation_credentials.get()
        if credentials:
            record.msg = _redact_text(record.getMessage(), credentials)
            record.args = ()
            if record.exc_info and record.exc_info[1] is not None:
                record.exc_text = _redact_text(
                    "".join(traceback.format_exception(record.exc_info[1])), credentials
                )
                record.exc_info = None
        return True


logging.getLogger("mcp.client.streamable_http").addFilter(_CredentialFilter())


class TokenProvider(Protocol):
    async def __call__(self) -> str: ...


class DenseMemClient:
    def __init__(
        self,
        endpoint: str,
        *,
        token: str | None = None,
        token_provider: TokenProvider | None = None,
        cloudflare_access: CloudflareAccess | None = None,
        timeout: float = 190.0,
    ) -> None:
        url = urlsplit(endpoint)
        if (
            url.scheme not in ("http", "https")
            or not url.hostname
            or url.username is not None
            or url.password is not None
            or url.query
            or url.fragment
        ):
            raise ValueError(
                "endpoint must be an HTTP(S) URL without URL credentials or query/fragment"
            )
        if (token is None) == (token_provider is None):
            raise ValueError("provide exactly one of token or token_provider")
        if token is not None and not _valid_token(token):
            raise ValueError("token must be a nonempty bearer credential without line breaks")
        if token_provider is not None and not callable(token_provider):
            raise ValueError("token_provider must be an async callable")
        if not math.isfinite(timeout) or timeout <= 0:
            raise ValueError("timeout must be positive and finite")
        if cloudflare_access is not None:
            if not isinstance(cloudflare_access, CloudflareAccess):
                raise ValueError("cloudflare_access must be CloudflareAccess or None")
            _cloudflare_access_uses_loopback_http(endpoint)
        self._cloudflare_access = cloudflare_access
        self.endpoint = endpoint
        self.timeout = timeout
        self._token = token
        self._token_provider = token_provider

    async def initialize(self) -> InitializeResult:
        return cast(InitializeResult, await self._execute("initialize"))

    async def list_tools(self) -> ListToolsResult:
        return cast(ListToolsResult, await self._execute("list_tools"))

    async def remember(
        self, request: RememberRequest, *, progress_callback: ProgressCallback | None = None
    ) -> RememberResult:
        return cast(
            RememberResult,
            await self._execute(
                "remember", cast(dict[str, Any], request), progress_callback=progress_callback
            ),
        )

    async def ingest_session(
        self, request: SessionRequest, *, progress_callback: ProgressCallback | None = None
    ) -> SessionResult:
        return cast(
            SessionResult,
            await self._execute(
                "ingest_session", cast(dict[str, Any], request), progress_callback=progress_callback
            ),
        )

    async def recall_memory(
        self, request: RecallRequest, *, progress_callback: ProgressCallback | None = None
    ) -> RecallResult:
        return cast(
            RecallResult,
            await self._execute(
                "recall_memory", cast(dict[str, Any], request), progress_callback=progress_callback
            ),
        )

    async def trace_memory(
        self, request: TraceRequest, *, progress_callback: ProgressCallback | None = None
    ) -> TraceResult:
        return cast(
            TraceResult,
            await self._execute(
                "trace_memory", cast(dict[str, Any], request), progress_callback=progress_callback
            ),
        )

    async def _execute(
        self,
        method: str,
        request: dict[str, Any] | None = None,
        *,
        progress_callback: ProgressCallback | None = None,
    ) -> Any:
        endpoint = self.endpoint
        access = self._cloudflare_access
        loopback_http = access is not None and _cloudflare_access_uses_loopback_http(endpoint)
        payload = copy.deepcopy(request)
        token = ""
        credentials = (access.client_id, access.client_secret) if access is not None else ()
        failure_credentials: tuple[str, ...] = ()
        credential_context = _operation_credentials.set(credentials)
        response_error: httpx.HTTPStatusError | None = None
        observer_failed = False

        async def report_progress(
            progress: float, total: float | None, message: str | None
        ) -> None:
            nonlocal observer_failed
            if observer_failed or progress_callback is None:
                return
            try:
                observed = progress_callback(progress, total, message)
                if inspect.isawaitable(observed):
                    await observed
            except Exception:
                observer_failed = True
                logging.getLogger(__name__).warning("progress_observer_failed operation=%s", method)

        async def inspect_response(response: httpx.Response) -> None:
            nonlocal response_error
            try:
                await _inspect_response(response)
            except httpx.HTTPStatusError as exc:
                # The SDK can swallow notification HTTP failures during transport cleanup.
                if response_error is None:
                    response_error = exc
                raise

        try:
            async with asyncio.timeout(self.timeout):
                token = await self._credential()
                credentials = (*credentials, token)
                failure_credentials = credentials if access is not None else ()
                _operation_credentials.set(credentials)
                headers = {"Authorization": f"Bearer {token}"}
                if access is not None:
                    headers["CF-Access-Client-Id"] = access.client_id
                    headers["CF-Access-Client-Secret"] = access.client_secret
                async with httpx.AsyncClient(
                    headers=headers,
                    timeout=httpx.Timeout(self.timeout, connect=min(10.0, self.timeout)),
                    follow_redirects=False,
                    trust_env=not loopback_http,
                    event_hooks={"response": [inspect_response]},
                ) as http:
                    async with streamable_http_client(endpoint, http_client=http) as streams:
                        async with ClientSession(streams[0], streams[1]) as session:
                            initialized = await session.initialize()
                            if method == "initialize":
                                return initialized
                            if method == "list_tools":
                                return await session.list_tools()
                            response = await session.call_tool(
                                method, payload,
                                progress_callback=(
                                    report_progress if progress_callback is not None else None
                                ),
                            )
                            result = response.structuredContent
                            if not isinstance(result, dict):
                                raise DenseMemProtocolError(
                                    "Dense-Mem did not return structured content"
                                )
                            if response.isError or result.get("processing_state") == "failed":
                                errors = result.get("errors")
                                fields = (
                                    errors[0] if isinstance(errors, list) and errors else result
                                )
                                code = fields.get("code") if isinstance(fields, dict) else None
                                result = _redact_fields(result, failure_credentials)
                                if code == "request_cancelled":
                                    raise DenseMemCancelledError(
                                        _public_message(result, credentials), result=result
                                    )
                                error_type = (
                                    DenseMemTimeoutError
                                    if code == "request_timeout"
                                    else DenseMemOperationError
                                )
                                raise error_type(
                                    _public_message(result, credentials), result=result
                                )
                            return result
        except DenseMemCancelledError:
            raise
        except asyncio.CancelledError:
            raise DenseMemCancelledError(
                "Dense-Mem operation cancelled; receipt is unknown"
            ) from None
        except Exception as exc:
            error = _translate_error(exc, credentials, failure_credentials)
            if response_error is not None and error.result is None:
                error = _translate_error(response_error, credentials, failure_credentials)
        finally:
            _operation_credentials.reset(credential_context)
        # Raising outside the handler excludes credential-bearing requests from __context__.
        raise error from None

    async def _credential(self) -> str:
        if self._token is not None:
            return self._token
        try:
            assert self._token_provider is not None
            token = await self._token_provider()
        except Exception:
            raise DenseMemAuthenticationError("Token provider failed") from None
        if not _valid_token(token):
            raise DenseMemAuthenticationError(
                "Token provider did not return a valid bearer credential"
            )
        return token

    async def retract_evidence(self, request: RetractEvidenceRequest) -> RetractEvidenceResult:
        return cast(
            RetractEvidenceResult,
            await self._execute("retract_evidence", cast(dict[str, Any], request)),
        )


def _valid_token(token: str) -> bool:
    return isinstance(token, str) and bool(token) and "\r" not in token and "\n" not in token


def _public_message(result: dict[str, Any], credentials: tuple[str, ...]) -> str:
    errors = result.get("errors")
    fields = errors[0] if isinstance(errors, list) and errors else result
    message = fields.get("message") if isinstance(fields, dict) else None
    if not isinstance(message, str):
        return "Dense-Mem operation failed"
    return _redact_text(message, credentials)[:512]


async def _inspect_response(response: httpx.Response) -> None:
    if not response.is_error:
        if response.status_code == 200 and response.headers.get("content-type", "").startswith(
            "application/json"
        ):
            try:
                JSONRPCMessage.model_validate_json(await response.aread())
            except ValidationError:
                raise DenseMemProtocolError("Dense-Mem returned an invalid MCP response") from None
        return
    body = bytearray()
    async for chunk in response.aiter_bytes():
        body.extend(chunk[: 16385 - len(body)])
        if len(body) > 16384:
            break
    fields: dict[str, Any] = {}
    if len(body) <= 16384:
        try:
            parsed = json.loads(body)
        except (ValueError, UnicodeDecodeError):
            parsed = None
        if isinstance(parsed, dict):
            fields = parsed
    correlation = response.headers.get("X-Correlation-ID")
    if correlation and "correlation_id" not in fields:
        fields["correlation_id"] = correlation
    response.extensions["densemem_error"] = fields
    response.raise_for_status()


_HTTP_DATE = re.compile(
    r"(?:"
    r"(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun), [0-9]{2} "
    r"(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) (?P<imf_year>[0-9]{4}) "
    r"[0-9]{2}:[0-9]{2}:[0-9]{2} GMT"
    r"|(?P<rfc850>(?:Monday|Tuesday|Wednesday|Thursday|Friday|Saturday|Sunday), [0-9]{2}-"
    r"(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)-[0-9]{2} "
    r"[0-9]{2}:[0-9]{2}:[0-9]{2} GMT)"
    r"|(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun) "
    r"(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) (?:[0-9]{2}| [0-9]) "
    r"[0-9]{2}:[0-9]{2}:[0-9]{2} (?P<asctime_year>[0-9]{4})"
    r")"
)


def _retry_after_seconds(response: httpx.Response) -> int | None:
    if response.status_code not in (429, 503):
        return None
    value = response.headers.get("Retry-After")
    if value is None:
        return None
    value = value.strip()
    try:
        if value.isascii() and value.isdecimal():
            return int(value)
        shape = _HTTP_DATE.fullmatch(value)
        if shape is None:
            return None
        deadline = parsedate_to_datetime(value)
        if deadline.tzinfo is None:
            deadline = deadline.replace(tzinfo=UTC)
        now = datetime.now(UTC)
        if shape.group("rfc850") is not None:
            # HTTP uses a rolling 50-year window instead of the email parser's fixed pivot.
            year = (now.year + 50) // 100 * 100 + deadline.year % 100
            if (year, *deadline.timetuple()[1:6]) > (now.year + 50, *now.timetuple()[1:6]):
                year -= 100
        else:
            # The email parser expands even zero-padded four-digit years below 0100.
            year = int(shape.group("imf_year") or shape.group("asctime_year"))
        deadline = deadline.replace(year=year)
        return max(0, math.ceil((deadline - now).total_seconds()))
    except (ValueError, TypeError, OverflowError):
        return None


def _translate_error(
    exc: Exception, credentials: tuple[str, ...], failure_credentials: tuple[str, ...]
) -> DenseMemError:
    if isinstance(exc, ExceptionGroup):
        return _translate_error(exc.exceptions[0], credentials, failure_credentials)
    if isinstance(exc, DenseMemError):
        return exc
    if isinstance(exc, (TimeoutError, httpx.TimeoutException)):
        return DenseMemTimeoutError("Dense-Mem operation timed out; receipt is unknown")
    if isinstance(exc, httpx.HTTPStatusError):
        status = exc.response.status_code
        cls = DenseMemAuthenticationError if status in (401, 403) else DenseMemTransportError
        fields = _redact_fields(
            exc.response.extensions.get("densemem_error"), failure_credentials
        ) or None
        return cls(
            _public_message(fields, credentials)
            if fields
            else f"Dense-Mem HTTP request failed ({status})",
            status_code=status,
            retry_after_seconds=_retry_after_seconds(exc.response),
            result=fields,
        )
    if isinstance(exc, httpx.TransportError):
        return DenseMemTransportError("Dense-Mem transport failed; receipt is unknown")
    if isinstance(exc, McpError):
        result = (
            _redact_fields(exc.error.data, failure_credentials)
            if isinstance(exc.error.data, dict)
            else None
        )
        protocol_cls = DenseMemTimeoutError if exc.error.code == 408 else DenseMemProtocolError
        return protocol_cls(
            _public_message(result, credentials) if result else "Dense-Mem MCP request failed",
            result=result,
            rpc_code=exc.error.code,
        )
    return DenseMemProtocolError("Dense-Mem returned an invalid MCP response")


T = TypeVar("T")


class SyncDenseMemClient:
    def __init__(
        self,
        endpoint: str,
        *,
        token: str | None = None,
        token_provider: TokenProvider | None = None,
        cloudflare_access: CloudflareAccess | None = None,
        timeout: float = 190.0,
    ) -> None:
        self._async = DenseMemClient(
            endpoint,
            token=token,
            token_provider=token_provider,
            cloudflare_access=cloudflare_access,
            timeout=timeout,
        )

    def retract_evidence(self, request: RetractEvidenceRequest) -> RetractEvidenceResult:
        return self._run(lambda: self._async.retract_evidence(request))

    @staticmethod
    def _run(operation: Callable[[], Coroutine[Any, Any, T]]) -> T:
        try:
            asyncio.get_running_loop()
        except RuntimeError:
            return asyncio.run(operation())
        raise RuntimeError("SyncDenseMemClient cannot run inside an event loop; use DenseMemClient")

    def initialize(self) -> InitializeResult:
        return self._run(self._async.initialize)

    def list_tools(self) -> ListToolsResult:
        return self._run(self._async.list_tools)

    def remember(
        self, request: RememberRequest, *, progress_callback: ProgressCallback | None = None
    ) -> RememberResult:
        return self._run(lambda: self._async.remember(request, progress_callback=progress_callback))

    def ingest_session(
        self, request: SessionRequest, *, progress_callback: ProgressCallback | None = None
    ) -> SessionResult:
        return self._run(
            lambda: self._async.ingest_session(request, progress_callback=progress_callback)
        )

    def recall_memory(
        self, request: RecallRequest, *, progress_callback: ProgressCallback | None = None
    ) -> RecallResult:
        return self._run(
            lambda: self._async.recall_memory(request, progress_callback=progress_callback)
        )

    def trace_memory(
        self, request: TraceRequest, *, progress_callback: ProgressCallback | None = None
    ) -> TraceResult:
        return self._run(
            lambda: self._async.trace_memory(request, progress_callback=progress_callback)
        )
