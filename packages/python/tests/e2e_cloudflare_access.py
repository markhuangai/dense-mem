"""Test-owned Service Auth wire witness for the registered production Python UAT."""

import asyncio
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import httpx

from densemem import CloudflareAccess, DenseMemAuthenticationError, DenseMemClient


async def verify_cloudflare_access(upstream, bearer, expected_tools):
    access = CloudflareAccess(
        client_id="uat-edge-client-id", client_secret="uat-edge-client-secret"
    )
    try:
        DenseMemClient("http://access.example.invalid/mcp", token=bearer, cloudflare_access=access)
    except ValueError as error:
        assert str(error) == "Cloudflare Access requires HTTPS or an HTTP loopback IP address"
        print("cloudflare_access_non_loopback_http_rejected: passed")
    else:
        raise AssertionError("Cloudflare Access accepted a non-loopback plaintext endpoint")
    forwarded = []

    class EdgeWitness(BaseHTTPRequestHandler):
        def log_message(self, format, *args):
            pass

        def reply(self, status, body=b"", content_type="application/json"):
            self.send_response(status)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_POST(self):
            self.connection.settimeout(15)
            if self.path != "/mcp":
                self.reply(404)
                return
            if (
                self.headers.get("CF-Access-Client-Id") != access.client_id
                or self.headers.get("CF-Access-Client-Secret") != access.client_secret
            ):
                self.reply(403, b'{"message":"Service Auth denied"}')
                return
            length = int(self.headers.get("Content-Length", "0"))
            if not 0 < length <= 16384:
                self.reply(413)
                return
            body = self.rfile.read(length)
            request = json.loads(body)
            if request.get("method") not in (
                "initialize", "notifications/initialized", "tools/list"
            ):
                self.reply(400)
                return
            headers = {
                name: self.headers[name]
                for name in ("Authorization", "Accept", "Content-Type", "Mcp-Session-Id",
                             "Mcp-Protocol-Version")
                if name in self.headers
            }
            with httpx.Client(timeout=10, follow_redirects=False) as client:
                with client.stream("POST", upstream, content=body, headers=headers) as response:
                    content = bytearray()
                    for chunk in response.iter_bytes():
                        content.extend(chunk[:1048577 - len(content)])
                        if len(content) > 1048576:
                            self.reply(502)
                            return
                    forwarded.append((request["method"], response.status_code))
                    self.send_response(response.status_code)
                    for name in ("Content-Type", "Mcp-Session-Id", "Mcp-Protocol-Version"):
                        if name in response.headers:
                            self.send_header(name, response.headers[name])
                    self.send_header("Content-Length", str(len(content)))
                    self.end_headers()
                    self.wfile.write(content)

        def do_GET(self):
            self.reply(405)

        def do_DELETE(self):
            self.reply(405)

    server = ThreadingHTTPServer(("127.0.0.1", 0), EdgeWitness)
    server.daemon_threads = True
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    endpoint = f"http://127.0.0.1:{server.server_port}/mcp"
    try:
        client = DenseMemClient(endpoint, token=bearer, cloudflare_access=access)
        assert (await client.initialize()).serverInfo.name
        assert {tool.name for tool in (await client.list_tools()).tools} == expected_tools
        assert any(method == "tools/list" and status == 200 for method, status in forwarded)
        print("cloudflare_access_positive_catalog: passed")
        before = len(forwarded)
        for pair in (None, CloudflareAccess(client_id="wrong-id", client_secret="wrong-secret")):
            try:
                await DenseMemClient(endpoint, token=bearer, cloudflare_access=pair).initialize()
            except DenseMemAuthenticationError as error:
                assert error.status_code == 403
            else:
                raise AssertionError("Service Auth rejection missing")
        assert len(forwarded) == before
        print("cloudflare_access_missing_wrong_denied_before_origin: passed")
        try:
            await DenseMemClient(
                endpoint, token="uat-invalid-densemem-bearer", cloudflare_access=access
            ).initialize()
        except DenseMemAuthenticationError as error:
            assert error.status_code == 401
        else:
            raise AssertionError("Dense-Mem bearer rejection missing")
        assert forwarded[-1] == ("initialize", 401)
        print("cloudflare_access_original_bearer_rejected_by_origin: passed")
    finally:
        await asyncio.to_thread(server.shutdown)
        server.server_close()
        thread.join(timeout=5)
        assert not thread.is_alive(), "Service Auth wire witness did not stop"
