import { describe, expect, it } from "vitest";
import { checkedResources, connectionExample, integrationClients, safeMCPResource } from "./connection-examples";
import type { OnboardingConnection } from "../onboarding-types";

// Frozen expected bodies. Tests never generate or update these files.
const goldens = import.meta.glob<string>("./onboarding-goldens/*.txt", { eager: true, query: "?raw", import: "default" });
const endpoint = "https://memory.example.test/lab/mcp";
const fixture: OnboardingConnection = {
  contract: "dense-mem.v2.8.0", resource: endpoint, named_resource: endpoint + "/c/dense-mem-setup",
  allow_browser_key_fallback: false, oauth_mode: "builtin", allow_oauth: true,
  requests: {
    remember: {
      target_space: "private", idempotency_key: "<new_retained_operation_key>",
      evidence: [{
        content: "Dense-Mem stores durable knowledge in PostgreSQL.", source_type: "manual",
        source: "architecture note", source_key: "example:durable-knowledge", source_revision: "1",
      }],
    },
    ingest_session: {
      idempotency_key: "<new_retained_operation_key>", framework: "generic", app_name: "notes",
      user_id: "external-user", session_id: "external-session",
      events: [{ event_id: "user-event-1", text: "Ari uses Go.", occurred_at: "2026-10-10T10:00:00Z" }],
    },
    recall_memory: { query: "Where does Dense-Mem store durable knowledge?", limit: 5, topic_limit: 3 },
    trace_memory: {
      evidence_id: "<returned_evidence_id>", include_evidence_content: true, include_transitions: true,
      max_events: 100, max_fragment_content_runes: 2000,
    },
  },
};

describe("onboarding connection examples", () => {
  it("supports exact mounted targets, fixed permitted alias and literal loopback only", () => {
    expect(safeMCPResource(endpoint,"/lab")).toBe(endpoint);
    expect(safeMCPResource(endpoint+"/c/dense-mem-setup","/lab")).toBe(endpoint+"/c/dense-mem-setup");
    expect(safeMCPResource("http://127.0.0.1:18080/lab/mcp","/lab")).toBe("http://127.0.0.1:18080/lab/mcp");
    expect(safeMCPResource("http://[::1]:18080/lab/mcp","/lab")).toBe("http://[::1]:18080/lab/mcp");
    for (const target of [
      "http://memory.example.test/lab/mcp", "https://user:secret@memory.example.test/lab/mcp",
      endpoint+"?token=secret",endpoint+"#fragment",endpoint+"/c/a%2fb", endpoint+"/c/-not-valid", endpoint+"/c/"+"a".repeat(65),
      "https://memory.example.test/mcp", "ftp://memory.example.test/lab/mcp", "//example.test/lab/mcp",
    ]) expect(safeMCPResource(target,"/lab")).toBeUndefined();
  });
  it("preserves default ports in the exact configured resource and its named OAuth audience", () => {
    const primary = "https://memory.example.test:443/lab/mcp";
    const named = primary + "/c/dense-mem-setup";
    const connection = { ...fixture, resource: primary, named_resource: named };
    expect(checkedResources(connection, "/lab", "https://portal.example.test")).toEqual({
      copyURL: primary, primary, named, allowOAuth: true,
    });
    expect(connectionExample("node", "oauth", named, connection)).toContain(`const endpoint = new URL("${named}");`);
    expect(safeMCPResource("http://127.0.0.1:80/lab/mcp", "/lab")).toBe("http://127.0.0.1:80/lab/mcp");
    expect(safeMCPResource("http://[::1]:80/lab/mcp", "/lab")).toBe("http://[::1]:80/lab/mcp");
    expect(safeMCPResource("https://memory.example.test:443/other/mcp", "/lab")).toBeUndefined();
    expect(checkedResources({ ...connection, named_resource: "https://other.example.test:443/lab/mcp/c/setup" }, "/lab", "https://portal.example.test").named).toBeUndefined();
  });

  it.each(["", ":80"])("preserves expanded IPv6 loopback resources with port spelling %j", (port) => {
    const primary = `http://[0:0:0:0:0:0:0:1]${port}/lab/mcp`;
    const suffix = "/c/dense-mem-setup";
    const named = primary + suffix;
    const connection = { ...fixture, resource: primary, named_resource: named };
    const origin = "https://portal.example.test";
    expect(checkedResources(connection, "/lab", origin)).toEqual({
      copyURL: primary, primary, named, allowOAuth: true,
    });
    // The compressed host is the same destination, but not the exact issued resource.
    const compressedNamed = `http://[::1]${port}/lab/mcp${suffix}`;
    expect(checkedResources({ ...connection, named_resource: compressedNamed }, "/lab", origin).named).toBeUndefined();
  });

  it.each([
    ["[2001:0db8:0:0:0:0:0:1]", "", "[2001:db8::1]"],
    ["[2001:0DB8:0:0:0:0:0:1]", ":443", "[2001:db8::1]"],
    ["[2001:db8::192.0.2.1]", ":443", "[2001:db8::c000:201]"],
  ])("preserves the exact HTTPS IPv6 resource %s%s", (literal, port, compressed) => {
    const primary = `https://${literal}${port}/lab/mcp`;
    const suffix = "/c/dense-mem-setup";
    const named = primary + suffix;
    const connection = { ...fixture, resource: primary, named_resource: named };
    const origin = "https://portal.example.test";
    expect(checkedResources(connection, "/lab", origin)).toEqual({
      copyURL: primary, primary, named, allowOAuth: true,
    });
    const normalizedNamed = `https://${compressed}${port}/lab/mcp${suffix}`;
    expect(checkedResources({ ...connection, named_resource: normalizedNamed }, "/lab", origin).named).toBeUndefined();
    expect(safeMCPResource(`http://${literal}/lab/mcp`, "/lab", "url-only")).toBeUndefined();
  });

  it.each(["", ":0443", ":08443"])("keeps configured hostname case and port %j for default and named resources", (port) => {
    const primary = `https://Memory.Example.test${port}/lab/mcp`;
    const named = primary + "/c/Dense-Mem_Setup";
    const connection = { ...fixture, resource: primary, named_resource: named };
    const origin = "https://portal.example.test";
    expect(checkedResources(connection, "/lab", origin)).toEqual({
      copyURL: primary, primary, named, allowOAuth: true,
    });
    const mismatchedParent = named.replace("Memory.Example", "memory.example");
    if (port) {
      const normalizedPort = named.replace(port, ":" + Number(port.slice(1)));
      expect(checkedResources({ ...connection, named_resource: normalizedPort }, "/lab", origin).named).toBeUndefined();
    }
    expect(checkedResources({ ...connection, named_resource: mismatchedParent }, "/lab", origin).named).toBeUndefined();
  });

  it.each(["b%C3%BCcher.example", "%E0%A4%95%E0%A4%BE.example", "%E0%A4%95%E0%A4%BE.example."])(
    "copies the exact configured default HTTPS URL for %s without enabling examples",
    (host) => {
      const origin = `https://${host}`;
      const resource = origin + "/lab/mcp";
      const connection = { ...fixture, resource, named_resource: resource + "/c/setup" };
      expect(checkedResources(connection, "/lab", "https://portal.example.test")).toEqual({
        copyURL: resource, primary: undefined, named: undefined, allowOAuth: false,
      });
      expect(checkedResources({ ...connection, resource: undefined, allow_browser_key_fallback: true }, "/lab", origin).copyURL).toBeUndefined();
    },
  );

  it("rejects alternate hostname spellings and mismatched structure for configured bare Copy", () => {
    const host = "b%C3%BCcher.example";
    const resource = `https://${host}/lab/mcp`;
    for (const refused of [
      "https://%62%C3%BCcher.example/lab/mcp", "https://b%c3%bccher.example/lab/mcp",
      "https://bücher.example/lab/mcp", resource.replace("cher", "ch%EF%BD%85r"), // Fullwidth e.
      resource.replace("cher", "%C2%ADcher"), resource.replace("cher", "%CD%8Fcher"), // U+00AD and U+034F.
      resource.replace(".example", "%2Eexample"), resource.replace(".example", "%E3%80%82example"),
      `https://${host}%2E/lab/mcp`, `https://${host}%E3%80%82/lab/mcp`, `https://${host}../lab/mcp`,
      `https://.${host}./lab/mcp`, resource.replace(".example", "..example."),
      `https://%C2%AD.${host}/lab/mcp`, "https://192.0.2.001/lab/mcp",
      `https://@${host}/lab/mcp`, `//${host}/lab/mcp`, `https://${host}:/lab/mcp`, `https://${host}:0/lab/mcp`,
      resource + "?", resource + "#", resource.replace("https:", "http:"),
      resource.replace("/lab/", "/lab/./"), resource.replace("/lab/", "/other/"), resource + "/c/setup",
    ]) expect(checkedResources({ ...fixture, resource: refused }, "/lab", "https://portal.example.test").copyURL).toBeUndefined();
  });

  it("copies the exact mounted IPv4-mapped loopback URL without enabling runnable examples", () => {
    const primary = "http://[::ffff:127.0.0.1]/lab/mcp";
    const connection = { ...fixture, resource: primary, named_resource: primary + "/c/setup" };
    const origin = "https://portal.example.test";
    expect(checkedResources(connection, "/lab", origin)).toEqual({
      copyURL: primary, primary: undefined, named: undefined, allowOAuth: false,
    });
    expect(safeMCPResource("http://[::ffff:192.0.2.1]/lab/mcp", "/lab", "url-only")).toBeUndefined();
  });

  it("allows the exact HTTP localhost URL to copy without offering aliases, OAuth or runnable code", () => {
    const local = "http://localhost:80/lab/mcp";
    expect(safeMCPResource(local, "/lab", "url-only")).toBe(local);
    expect(safeMCPResource(local, "/lab")).toBeUndefined();
    expect(safeMCPResource("http://localhost.example.test/lab/mcp", "/lab", "url-only")).toBeUndefined();
    const connection = { ...fixture, resource: local, named_resource: local + "/c/dense-mem-setup" };
    expect(checkedResources(connection, "/lab", "https://portal.example.test")).toEqual({
      copyURL: local, primary: undefined, named: undefined, allowOAuth: false,
    });
    expect(checkedResources({ ...connection, resource: undefined, allow_browser_key_fallback: true }, "/lab", "http://localhost:18080")).toEqual({
      copyURL: "http://localhost:18080/lab/mcp", primary: undefined, named: undefined, allowOAuth: false,
    });
  });

  it("keeps checked browser fallback key-only and fails closed on ambiguous state", () => {
    const missing = {...fixture, resource:undefined, named_resource:undefined, allow_browser_key_fallback:true};
    expect(checkedResources(missing,"/lab","http://127.0.0.1:18080")).toEqual({
      copyURL:"http://127.0.0.1:18080/lab/mcp",primary:"http://127.0.0.1:18080/lab/mcp",named:undefined,allowOAuth:false,
    });
    expect(checkedResources({...missing,allow_browser_key_fallback:false},"/lab","https://example.test").primary).toBeUndefined();
    expect(checkedResources(fixture,"/wrong","https://example.test").allowOAuth).toBe(false);
  });
  const cases = integrationClients.flatMap(({ id }) =>
    (["key", "oauth"] as const).map((auth) => ({
      id, auth, resource: auth === "key" ? endpoint : endpoint + "/c/dense-mem-setup",
      file: `./onboarding-goldens/${id}-${auth}.${id === "node" ? "mjs" : "py"}.txt`,
    })),
  );

  it.each(cases)("$id $auth matches its complete reviewed copy", ({ id, auth, resource, file }) => {
    const expected = goldens[file];
    expect(expected).toBeTypeOf("string");
    const content = connectionExample(id, auth, resource, fixture);
    expect(content).toBe(expected);
    expect(content).toContain(auth === "key" ? "DENSEMEM_API_KEY" : "DENSEMEM_OAUTH_ACCESS_TOKEN");
    expect(content).not.toContain(auth === "key" ? "DENSEMEM_OAUTH_ACCESS_TOKEN" : "DENSEMEM_API_KEY");
    expect(content).not.toContain("submission_status");
    expect(content).not.toMatch(/<new_retained_operation_key>|<returned_evidence_id>/);
    expect(content).toContain("Trace evidence:");
    if (id === "node") {
      expect(content).toContain([
        'const result = name === "remember" || name === "ingest_session"',
        '    ? await client.callTool(params, undefined, { timeout: 200_000 })',
        '    : await client.callTool(params);',
      ].join("\n"));
      expect(content?.match(/timeout:/g)).toHaveLength(1);
      expect(content).toContain("await client.connect(transport);");
      expect(content).toContain("await client.listTools();");
      expect(content).toContain('await call("recall_memory", requests.recall_memory);');
      expect(content).toContain('await call("trace_memory", { ...requests.trace_memory, evidence_id: id });');
    }
    if (id === "langchain") {
      expect(content).toContain("retriever.ainvoke");
      expect(content).not.toMatch(/DENSEMEM_(REMEMBER|SESSION)_KEY|target_space|ingest_session|Ari uses Go\./);
    }
  });

  it("does not include a native ADK event or write key without an admitted session example", () => {
    const readOnly = { ...fixture, requests: { ...fixture.requests, ingest_session: undefined } };
    const copy = connectionExample("adk", "key", endpoint, readOnly);
    expect(copy).toContain("await memory.search_memory(");
    expect(copy).not.toMatch(/DENSEMEM_SESSION_KEY|DENSEMEM_REMEMBER_KEY|add_session_to_memory|Ari uses Go\./);
  });

  it.each(["node", "python", "adk", "langchain"] as const)("gives accurate issuer guidance for %s OAuth copies", (id) => {
    const external = { ...fixture, oauth_mode: "external" } as const;
    const copy = connectionExample(id, "oauth", endpoint, external);
    expect(copy).toContain("configured issuer with the required MCP audience and scopes");
    expect(copy).not.toContain("issued for this exact MCP resource");
  });

  it("uses a native escaped literal for a Python recall query", () => {
    const query = 'Find "Ari" in C:\\notes.\nCafé';
    const connection = { ...fixture, requests: { ...fixture.requests, recall_memory: { query } } };
    const copy = connectionExample("langchain", "key", endpoint, connection);
    expect(copy).toContain(`query = ${JSON.stringify(query)}`);
    expect(copy).not.toContain("json.loads");
  });

  it("has exactly eight distinct copies and rejects unrecognized or incomplete contracts", () => {
    expect(Object.keys(goldens).sort()).toEqual(cases.map(({ file }) => file).sort());
    expect(new Set(Object.values(goldens)).size).toBe(8);
    expect(connectionExample("node", "key", endpoint, { ...fixture, contract: "old" })).toBeUndefined();
    expect(connectionExample("node", "key", endpoint, { ...fixture, requests: { ...fixture.requests, trace_memory: undefined } })).toBeUndefined();
  });
});
