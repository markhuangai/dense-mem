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

// The URL parser owns IDNA. For configured plain-text Copy, require the exact
// Go escape spelling and label boundaries without ignored or compatibility text.
function isServerEscapedDNSName(rawHost: string, hostname: string) {
  if (!rawHost.includes("%") || hostname.length > (hostname.endsWith(".") ? 254 : 253)) return false;
  const encoded = rawHost.split(".");
  const ascii = hostname.split(".");
  return encoded.length === ascii.length && encoded.every((part, i) => {
    // A single literal DNS root terminator must also be present in the parsed name.
    if (part === "") return i === encoded.length - 1 && ascii[i] === "";
    const label = decodeURIComponent(part);
    return ascii[i].length > 0 && ascii[i].length <= 63
      && !/\p{Default_Ignorable_Code_Point}/u.test(label) && label.normalize("NFKC") === label
      && encodeURIComponent(label) === part
      && (part === label ? label.toLowerCase() === ascii[i] : ascii[i].startsWith("xn--"));
  });
}

// Match the mounted route and keep the server's exact resource identifier.
export function safeMCPResource(
  raw: string, mount: string, purpose: "example" | "url-only" | "configured-copy" | "configured-prefix-copy" = "example",
): string | undefined {
  try {
    const url = new URL(raw);
    if (url.username || url.password || raw.includes("?") || raw.includes("#")) return;
    const literalLoopback = /^127(?:\.\d{1,3}){3}$/.test(url.hostname) || url.hostname === "[::1]";
    // Browser URL serialization renders IPv4-mapped loopback as hexadecimal IPv6.
    const copyOnlyLocal = purpose !== "example" && (
      url.hostname === "localhost" || /^\[::ffff:7f[0-9a-f]{2}:[0-9a-f]{1,4}\]$/.test(url.hostname)
    );
    if (url.protocol !== "https:" && !(url.protocol === "http:" && (literalLoopback || copyOnlyLocal))) return;
    // A parsed bracketed host is a numeric IPv6 address. Accept differences
    // in its raw literal spelling for comparison only (up to 45 characters
    // including a dotted-decimal tail). Keep the resource verbatim for OAuth.
    const ipv6Literal = url.hostname.startsWith("[");
    const hostStart = url.protocol.length + 2;
    const rawHost = ipv6Literal
      ? /^\[[0-9a-f:.]{2,45}\]/i.exec(raw.slice(hostStart))?.[0]
      : /^[^/:]+/.exec(raw.slice(hostStart))?.[0];
    if (!rawHost) return;
    const hostForComparison = ipv6Literal ? url.hostname : rawHost.replace(/[A-Z]/g, (letter) => letter.toLowerCase());
    const suffix = raw.slice(hostStart + rawHost.length);
    const port = /^:([0-9]+)(?=\/)/.exec(suffix);
    const expectedPort = url.port || (url.protocol === "https:" ? "443" : "80");
    if (port && port[1].replace(/^0+(?=[0-9])/, "") !== expectedPort) return;
    const path = port ? suffix.slice(port[0].length) : suffix;
    if (raw.slice(0, hostStart) !== url.protocol + "//" || path !== url.pathname) return;
    const root = `${mount}/mcp`;
    const prefixCopy = purpose === "configured-prefix-copy";
    // Match the server's canonical, unreserved prefix segments and the bare endpoint.
    const defaultResource = prefixCopy
      ? mount === "" && url.port !== "0" && /^(?:\/[A-Za-z0-9._~-]+)+\/mcp$/.test(path)
      : path === root;
    if (!defaultResource && (prefixCopy || !path.startsWith(root + "/c/") || !safeAlias.test(path.slice(root.length + 3)))) return;
    if (hostForComparison !== url.hostname && !(
      (purpose === "configured-copy" || prefixCopy) && url.protocol === "https:" && url.port !== "0"
      && defaultResource && isServerEscapedDNSName(rawHost, url.hostname)
    )) return;
    return raw;
  } catch { return; }
}

export function checkedResources(connection: OnboardingConnection, mount: string, origin: string, configuredPrefixCopy = false) {
  if (configuredPrefixCopy) {
    const copyURL = connection.resource ? safeMCPResource(connection.resource, mount, "configured-prefix-copy") : undefined;
    return { copyURL, primary: undefined, named: undefined, allowOAuth: false };
  }
  const raw = connection.resource ?? (connection.allow_browser_key_fallback ? origin + mount + "/mcp" : "");
  const copyURL = safeMCPResource(raw, mount, connection.resource ? "configured-copy" : "url-only");
  const primary = safeMCPResource(raw, mount);
  const named = connection.resource && primary && connection.named_resource?.startsWith(primary + "/c/")
    ? safeMCPResource(connection.named_resource, mount) : undefined;
  return { copyURL, primary, named, allowOAuth: Boolean(primary && connection.resource && connection.allow_oauth) };
}

function withoutKeys(value: Record<string, unknown>, ...keys: string[]) {
  return Object.fromEntries(Object.entries(value).filter(([key]) => !keys.includes(key)));
}

// The registry returns JSON values. Render them as readable, escaped Python literals.
function pythonLiteral(value: unknown, depth = 0): string {
  if (value === null) return "None";
  if (typeof value === "boolean") return value ? "True" : "False";
  if (typeof value === "string" || typeof value === "number") return JSON.stringify(value);
  if (typeof value !== "object") throw new TypeError("Connection examples require JSON values.");
  const rows = Array.isArray(value)
    ? value.map((item) => pythonLiteral(item, depth + 1))
    : Object.entries(value).map(([key, item]) => `${JSON.stringify(key)}: ${pythonLiteral(item, depth + 1)}`);
  const [open, close] = Array.isArray(value) ? ["[", "]"] : ["{", "}"];
  if (!rows.length) return open + close;
  const indent = "    ".repeat(depth);
  return `${open}\n${rows.map((row) => indent + "    " + row + ",").join("\n")}\n${indent}${close}`;
}

function pythonProgram(imports: string[], setup: string, main: string) {
  const additionalImports = imports.length ? "\n" + imports.join("\n") + "\n" : "";
  return `import asyncio
import os
from densemem import DenseMemClient
${additionalImports}
${setup}

async def main():
${main}


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except Exception:
        raise SystemExit("Dense-Mem connection or operation failed. Check the resource, credential scopes and server availability.") from None
`;
}

export function connectionExample(client: IntegrationClient, auth: ConnectionAuth, resource: string, connection: OnboardingConnection) {
  if (connection.contract !== contract) return;
  const { remember, ingest_session: intake, recall_memory: recall, trace_memory: traceRequest } = connection.requests;
  if (!recall || !traceRequest) return;
  const traceOptions = withoutKeys(traceRequest, "evidence_id");
  const requests = {
    ...(remember && { remember: withoutKeys(remember, "idempotency_key") }),
    ...(intake && { ingest_session: withoutKeys(intake, "idempotency_key", "session_id") }),
    recall_memory: recall,
    trace_memory: traceOptions,
  };

  const tokenEnv = auth === "key" ? "DENSEMEM_API_KEY" : "DENSEMEM_OAUTH_ACCESS_TOKEN";
  const oauthGuide = connection.oauth_mode === "external"
    ? "Use an access token from the configured issuer with the required MCP audience and scopes."
    : "Use an access token issued for this exact MCP resource.";
  if (client === "node") {
    const oauthComment = auth === "oauth" ? `// ${oauthGuide}\n// Never use a refresh token.\n` : "";
    return `import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";

const endpoint = new URL(${JSON.stringify(resource)});
${oauthComment}const requests = ${JSON.stringify(requests, null, 2)};
const client = new Client({ name: "dense-mem-setup", version: "1.0.0" });

function fail(message) {
  console.error(message);
  process.exitCode = 1;
}

async function call(name, args) {
  const params = { name, arguments: args };
  // The SDK's read timeout is unchanged; synchronous writes can take longer.
  const result = name === "remember" || name === "ingest_session"
    ? await client.callTool(params, undefined, { timeout: 200_000 })
    : await client.callTool(params);
  if (result.isError || !result.structuredContent) throw new Error("The MCP operation did not complete.");
  return result.structuredContent;
}

async function main() {
  const token = process.env.${tokenEnv};
  if (!token) return fail("Set ${tokenEnv} before running.");
  const transport = new StreamableHTTPClientTransport(endpoint, {
    requestInit: { headers: { Authorization: "Bearer " + token } },
  });
  try {
    await client.connect(transport);
    const { tools } = await client.listTools();
    const listed = new Set(tools.map((tool) => tool.name));
    if (!listed.has("recall_memory") || !listed.has("trace_memory")) return fail("This credential must allow Recall and Trace.");

    const remember = listed.has("remember") && requests.remember;
    const intake = listed.has("ingest_session") && requests.ingest_session;
    const rememberKey = remember ? process.env.DENSEMEM_REMEMBER_KEY : undefined;
    const sessionKey = intake ? process.env.DENSEMEM_SESSION_KEY : undefined;
    if ((remember && !rememberKey) || (intake && !sessionKey) || (rememberKey && rememberKey === sessionKey)) {
      return fail("Set distinct retained operation keys for the writes you are allowed to run.");
    }
    // For a retry, keep the original request and its operation key.
    if (remember) {
      const receipt = await call("remember", { ...remember, idempotency_key: rememberKey });
      const id = receipt.evidence?.find((entry) => entry.evidence_id)?.evidence_id;
      if (receipt.processing_state !== "completed" || receipt.space_kind !== "private" || !id) {
        return fail("Remember did not return completed private Evidence.");
      }
      console.log("Remember evidence:", id);
    }
    if (intake) {
      const receipt = await call("ingest_session", { ...intake, idempotency_key: sessionKey, session_id: sessionKey });
      if (receipt.processing_state !== "completed" || !["stored", "no_memory"].includes(receipt.memory_outcome)) {
        return fail("Session intake did not return a terminal outcome.");
      }
      console.log("Session intake:", receipt.memory_outcome);
    }

    const recall = await call("recall_memory", requests.recall_memory);
    const id = recall.results[0]?.evidence_id;
    if (!id) return fail("No matching Evidence is visible to this credential. Add it with a permitted writer and try again.");
    const trace = await call("trace_memory", { ...requests.trace_memory, evidence_id: id });
    if (trace.evidence?.evidence_id !== id) return fail("Trace did not return the recalled Evidence.");
    console.log("Trace evidence:", id);
  } finally {
    await client.close();
  }
}

await main().catch(() => fail("Dense-Mem connection or operation failed. Check the resource, credential scopes and server availability."));
`;
  }

  const tokenCallback = auth === "oauth" ? `

# ${oauthGuide}
# Never use a refresh token.
async def access_token():
    return os.environ["DENSEMEM_OAUTH_ACCESS_TOKEN"]` : "";
  const authLine = auth === "key"
    ? "    auth = {\"token\": os.environ[\"DENSEMEM_API_KEY\"]}"
    : "    auth = {\"token_provider\": access_token}";
  const discovery = `${authLine}
    client = DenseMemClient(endpoint, **auth)
    tools = {tool.name for tool in (await client.list_tools()).tools}
    if not {"recall_memory", "trace_memory"} <= tools:
        raise SystemExit("This credential must allow Recall and Trace.")`;
  const trace = (options: string) => `    if not evidence_id:
        raise SystemExit("No matching Evidence is visible to this credential. Add it with a permitted writer and try again.")
    trace = await client.trace_memory({**${options}, "evidence_id": evidence_id})
    if not trace["evidence"] or trace["evidence"]["evidence_id"] != evidence_id:
        raise SystemExit("Trace did not return the recalled Evidence.")
    print("Trace evidence:", evidence_id)`;

  if (client === "python") {
    const setup = `endpoint = ${pythonLiteral(resource)}
requests = ${pythonLiteral(requests)}${tokenCallback}`;
    return pythonProgram([], setup, `${discovery}

    remember = requests.get("remember") if "remember" in tools else None
    intake = requests.get("ingest_session") if "ingest_session" in tools else None
    remember_key = os.getenv("DENSEMEM_REMEMBER_KEY") if remember else None
    session_key = os.getenv("DENSEMEM_SESSION_KEY") if intake else None
    if ((remember and not remember_key) or (intake and not session_key)
            or (remember_key and remember_key == session_key)):
        raise SystemExit("Set distinct retained operation keys for the writes you are allowed to run.")
    # For a retry, keep the original request and its operation key.
    if remember:
        receipt = await client.remember({**remember, "idempotency_key": remember_key})
        evidence_id = next((item["evidence_id"] for item in receipt["evidence"] if item.get("evidence_id")), None)
        if receipt["processing_state"] != "completed" or receipt["space_kind"] != "private" or not evidence_id:
            raise SystemExit("Remember did not return completed private Evidence.")
        print("Remember evidence:", evidence_id)
    if intake:
        receipt = await client.ingest_session({**intake, "idempotency_key": session_key, "session_id": session_key})
        if receipt["processing_state"] != "completed" or receipt["memory_outcome"] not in ("stored", "no_memory"):
            raise SystemExit("Session intake did not return a terminal outcome.")
        print("Session intake:", receipt["memory_outcome"])

    recall = await client.recall_memory(requests["recall_memory"])
    evidence_id = recall["results"][0]["evidence_id"] if recall["results"] else None
${trace('requests["trace_memory"]')}`);
  }

  if (typeof recall.query !== "string" || !recall.query) return;
  const readSetup = `endpoint = ${pythonLiteral(resource)}
query = ${pythonLiteral(recall.query)}
trace_options = ${pythonLiteral(traceOptions)}${tokenCallback}`;
  if (client === "adk") {
    const events = intake?.events;
    const event = Array.isArray(events) ? events[0] : undefined;
    const eventText = typeof event?.text === "string" && event.text ? event.text : undefined;
    const imports = [
      ...(eventText ? ["from google.adk.events import Event","from google.adk.sessions import Session","from google.genai import types"] : []),
      "from densemem.adk import DenseMemMemoryService",
    ];
    const adkAuth = auth === "key"
      ? "token=auth[\"token\"], bound_user_id=user_id"
      : "credential_provider=credential_for";
    const callback = auth === "oauth" ? `

async def credential_for(requested_app, requested_user):
    if (requested_app, requested_user) != (app_name, user_id):
        raise ValueError("This access token belongs to a different ADK context.")
    return await access_token()` : "";
    const setup = readSetup + `

app_name, user_id = "dense-mem-setup", "example-user"` + callback;
    const eventBlock = eventText ? `    if "ingest_session" in tools:
        session_id = os.getenv("DENSEMEM_SESSION_KEY")
        if not session_id:
            raise SystemExit("Set DENSEMEM_SESSION_KEY before submitting the example event.")
        event_text = ${pythonLiteral(eventText)}
        # For a retry, retain this session ID and the exact immutable events.
        session = Session(
            app_name=app_name,
            user_id=user_id,
            id=session_id,
            events=[Event(
                id="setup-user-event",
                author="user",
                timestamp=1792497600,
                content=types.Content(role="user", parts=[types.Part(text=event_text)]),
            )],
        )
        await memory.add_session_to_memory(session)
        search_query = event_text
` : "";
    return pythonProgram(imports, setup, `${discovery}

    memory = DenseMemMemoryService(endpoint, ${adkAuth})
    search_query = query
${eventBlock}    response = await memory.search_memory(app_name=app_name, user_id=user_id, query=search_query)
    evidence_id = response.memories[0].id if response.memories else None
${trace("trace_options")}`);
  }

  return pythonProgram(["from densemem.langchain import DenseMemRetriever"], readSetup, `${discovery}

    # Read-only: this query needs matching Evidence visible to this credential.
    retriever = DenseMemRetriever(endpoint, k=${pythonLiteral(recall.limit ?? 5)}, **auth)
    documents = await retriever.ainvoke(query)
    evidence_id = documents[0].metadata["densemem"]["evidence_id"] if documents else None
${trace("trace_options")}`);
}
