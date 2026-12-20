import type { OnboardingConnection } from "../onboarding-types";

export type ConnectionAuth = "key" | "oauth";
export type IntegrationClient = "node" | "python" | "adk" | "langchain";
export const integrationClients: Array<{ id: IntegrationClient; name: string; install: string }> = [
  { id: "node", name: "Node MCP SDK", install: "Node.js 20+: npm install @modelcontextprotocol/sdk@1.32.2 · save as connect.mjs and run node connect.mjs" },
  { id: "python", name: "Python", install: "Python 3.11–3.14: pip install densemem · save as connect.py and run python connect.py" },
  { id: "adk", name: "Google ADK", install: "Python 3.11–3.14: pip install 'densemem[adk]' · save as connect.py and run python connect.py" },
  { id: "langchain", name: "LangChain", install: "Python 3.11–3.14: pip install 'densemem[langchain]' · save as connect.py and run python connect.py" },
];

const contract = "dense-mem.v2.8.0";
const safeAlias = /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/;

// Match the mounted route and keep the server's exact resource identifier.
// WHATWG drops a default :443/:80; no other URL normalization is accepted.
export function safeMCPResource(raw: string, mount: string, purpose: "example" | "url-only" = "example"): string | undefined {
  try {
    const url = new URL(raw);
    if (url.username || url.password || raw.includes("?") || raw.includes("#")) return;
    const literalLoopback = /^127(?:\.\d{1,3}){3}$/.test(url.hostname) || url.hostname === "[::1]";
    const copyLocalhost = purpose === "url-only" && url.hostname === "localhost";
    if (url.protocol !== "https:" && !(url.protocol === "http:" && (literalLoopback || copyLocalhost))) return;
    const defaultPort = url.protocol === "https:" ? "443" : "80";
    const exactWithDefaultPort = `${url.protocol}//${url.hostname}:${defaultPort}${url.pathname}`;
    if (raw !== url.href && raw !== exactWithDefaultPort) return;
    const root = `${mount}/mcp`;
    if (url.pathname !== root && !(url.pathname.startsWith(root + "/c/") && safeAlias.test(url.pathname.slice(root.length + 3)))) return;
    return raw;
  } catch { return; }
}

export function checkedResources(connection: OnboardingConnection, mount: string, origin: string) {
  const raw = connection.resource ?? (connection.allow_browser_key_fallback ? origin + mount + "/mcp" : "");
  const copyURL = safeMCPResource(raw, mount, "url-only");
  const primary = safeMCPResource(raw, mount);
  const named = connection.resource && primary && connection.named_resource?.startsWith(primary + "/c/")
    ? safeMCPResource(connection.named_resource, mount) : undefined;
  return { copyURL, primary, named, allowOAuth: Boolean(primary && connection.resource && connection.allow_oauth) };
}

function secretName(auth: ConnectionAuth) {
  return auth === "key" ? "DENSEMEM_API_KEY" : "DENSEMEM_OAUTH_ACCESS_TOKEN";
}

function pythonData(value: unknown): string {
  return `json.loads(${JSON.stringify(JSON.stringify(value))})`;
}

function authPython(auth: ConnectionAuth) {
  return auth === "key" ? `options = {"token": os.environ["DENSEMEM_API_KEY"]}` : `# Obtain the access token separately for this exact resource. Never use a refresh token.
async def access_token():
    return os.environ["DENSEMEM_OAUTH_ACCESS_TOKEN"]

options = {"token_provider": access_token}`;
}

function pythonProgram(setup: string, main: string) {
  return `import asyncio
import json
import os
from densemem import DenseMemClient
${setup}

async def main():
${main}

if __name__ == "__main__":
    try:
        asyncio.run(main())
    except Exception:
        raise SystemExit("Dense-Mem client verification failed.") from None
`;
}

export function connectionExample(client: IntegrationClient, auth: ConnectionAuth, resource: string, connection: OnboardingConnection) {
  if (connection.contract !== contract) return;
  const requests = connection.requests;
  if (!requests.recall_memory || !requests.trace_memory) return;
  if (client === "node") {
    return `import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";

const endpoint = new URL(${JSON.stringify(resource)});
const token = process.env.${secretName(auth)};
if (!token) throw new Error("Supply the credential for this exact MCP resource.");
const requests = ${JSON.stringify(requests, null, 2)};
const client = new Client({ name: "dense-mem-setup", version: "1.0.0" });
const transport = new StreamableHTTPClientTransport(endpoint, {
  requestInit: { headers: { Authorization: "Bearer " + token } },
});
function requireEnv(name) {
  const value = process.env[name];
  if (!value) throw new Error("Retain the required operation key before writing.");
  return value;
}
async function call(name, args) {
  const params = { name, arguments: args };
  // Leave the SDK default on reads; allow the bounded server write to finish.
  const result = name === "remember" || name === "ingest_session"
    ? await client.callTool(params, undefined, { timeout: 200_000 })
    : await client.callTool(params);
  if (result.isError || !result.structuredContent) throw new Error("The MCP operation did not complete.");
  return result.structuredContent;
}
try {
  await client.connect(transport);
  const { tools } = await client.listTools();
  const listed = new Set(tools.map((tool) => tool.name));
  if (!listed.has("recall_memory") || !listed.has("trace_memory")) throw new Error("Read access required.");
  if (requests.remember && listed.has("remember")) {
    const request = { ...requests.remember, idempotency_key: requireEnv("DENSEMEM_REMEMBER_KEY") };
    // Retain the exact request and this key if a retry is needed.
    const receipt = await call("remember", request);
    if (receipt.processing_state !== "completed" || receipt.space_kind !== "private"
        || !receipt.evidence.some((item) => item.evidence_id)) throw new Error("Private Remember did not complete.");
    console.log("Remember verified");
  }
  if (requests.ingest_session && listed.has("ingest_session")) {
    const key = requireEnv("DENSEMEM_SESSION_KEY");
    const request = { ...requests.ingest_session, idempotency_key: key, session_id: key };
    const receipt = await call("ingest_session", request);
    if (receipt.processing_state !== "completed" || !["stored", "no_memory"].includes(receipt.memory_outcome)) {
      throw new Error("Session intake did not complete.");
    }
    console.log("Session verified: " + receipt.memory_outcome);
  }
  const recall = await call("recall_memory", requests.recall_memory);
  const id = recall.results[0]?.evidence_id;
  if (!id) throw new Error("Write or select visible Evidence before trying this Recall.");
  const trace = await call("trace_memory", { ...requests.trace_memory, evidence_id: id });
  if (trace.evidence?.evidence_id !== id) throw new Error("Trace did not return the recalled Evidence.");
  console.log("Recall and Trace verified");
} catch {
  console.error("Dense-Mem client verification failed.");
  process.exitCode = 1;
} finally {
  await client.close();
}
`;
  }

  const common = `
endpoint = ${JSON.stringify(resource)}
requests = ${pythonData(requests)}
${authPython(auth)}`;
  const verify = `    tools = {tool.name for tool in (await client.list_tools()).tools}
    if not {"recall_memory", "trace_memory"} <= tools:
        raise ValueError("Read access required.")`;
  const trace = `    if not results:
        raise ValueError("Write or select visible Evidence before trying this Recall.")
    evidence_id = results[0]
    traced = await client.trace_memory({**requests["trace_memory"], "evidence_id": evidence_id})
    if not traced["evidence"] or traced["evidence"]["evidence_id"] != evidence_id:
        raise ValueError("Trace did not return the recalled Evidence.")
    print("Recall and Trace verified")`;
  if (client === "python") {
    return pythonProgram(common, `    client = DenseMemClient(endpoint, **options)
${verify}
    if "remember" in tools and "remember" in requests:
        request = {**requests["remember"], "idempotency_key": os.environ["DENSEMEM_REMEMBER_KEY"]}
        # Keep the exact request and its key for any retry.
        receipt = await client.remember(request)
        if receipt["processing_state"] != "completed" or receipt["space_kind"] != "private" or not any(
            item.get("evidence_id") for item in receipt["evidence"]
        ):
            raise ValueError("Private Remember did not complete.")
        print("Remember verified")
    if "ingest_session" in tools and "ingest_session" in requests:
        key = os.environ["DENSEMEM_SESSION_KEY"]
        request = {**requests["ingest_session"], "idempotency_key": key, "session_id": key}
        receipt = await client.ingest_session(request)
        if receipt["processing_state"] != "completed" or receipt["memory_outcome"] not in ("stored", "no_memory"):
            raise ValueError("Session intake did not complete.")
        print("Session verified: " + receipt["memory_outcome"])
    recall = await client.recall_memory(requests["recall_memory"])
    results = [entry["evidence_id"] for entry in recall["results"]]
${trace}`);
  }
  if (client === "adk") {
    const adkAuth = auth === "key" ? `    memory = DenseMemMemoryService(endpoint, token=options["token"], bound_user_id=user_id)` : `    memory = DenseMemMemoryService(endpoint, credential_provider=credential_for)`;
    const callback = auth === "oauth" ? `
async def credential_for(app_name, user_id):
    if (app_name, user_id) != ("dense-mem-setup", "example-user"):
        raise ValueError("This access token belongs to a different ADK context.")
    return await access_token()
` : "";
    return pythonProgram(`
from google.adk.events import Event
from google.adk.sessions import Session
from google.genai import types
from densemem.adk import DenseMemMemoryService
${common}
${callback}`, `    client = DenseMemClient(endpoint, **options)
${verify}
    app_name, user_id = "dense-mem-setup", "example-user"
${adkAuth}
    if "ingest_session" in tools and "ingest_session" in requests:
        # Retain this session ID and its immutable events for any retry.
        session = Session(app_name=app_name, user_id=user_id, id=os.environ["DENSEMEM_SESSION_KEY"],
                          events=[Event(id="setup-user-event", author="user", timestamp=1792497600,
                                        content=types.Content(role="user", parts=[types.Part(text="Ari uses Go.")]))])
        await memory.add_session_to_memory(session)
        print("ADK session verified")
    response = await memory.search_memory(app_name=app_name, user_id=user_id, query=requests["recall_memory"]["query"])
    results = [entry.id for entry in response.memories]
${trace}`);
  }
  return pythonProgram(`from densemem.langchain import DenseMemRetriever
${common}`, `    # Read-only. Populate private Evidence using a permitted writer before running this.
    client = DenseMemClient(endpoint, **options)
${verify}
    retriever = DenseMemRetriever(endpoint=endpoint, **options, k=5)
    documents = await retriever.ainvoke(requests["recall_memory"]["query"])
    results = [document.metadata["densemem"]["evidence_id"] for document in documents]
${trace}`);
}
