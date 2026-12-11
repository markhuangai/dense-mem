import { createServer, request } from "node:http";

const target = new URL(process.argv[2]);
if (target.protocol !== "http:" || target.username || target.password) throw new Error("expected the isolated HTTP application target");
const server = createServer((incoming, response) => {
  if (!incoming.url.startsWith("/") || incoming.url.startsWith("//")) {
    response.writeHead(400).end();
    return;
  }
  const upstream = request(target, {
    path: incoming.url,
    method: incoming.method,
    headers: { ...incoming.headers, host: target.host },
  }, (received) => {
    response.writeHead(received.statusCode, received.headers);
    received.pipe(response);
  });
  upstream.on("error", () => {
    if (response.headersSent) response.destroy();
    else response.writeHead(502).end();
  });
  response.on("close", () => upstream.destroy());
  incoming.pipe(upstream);
});
server.listen(18080, "127.0.0.1");
for (const signal of ["SIGINT", "SIGTERM"]) {
  process.on(signal, () => {
    server.close();
    server.closeAllConnections();
  });
}
