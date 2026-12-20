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
      expect(content).not.toMatch(/await client\.(remember|ingest_session)/);
    }
  });

  it("has exactly eight distinct copies and rejects unrecognized or incomplete contracts", () => {
    expect(Object.keys(goldens).sort()).toEqual(cases.map(({ file }) => file).sort());
    expect(new Set(Object.values(goldens)).size).toBe(8);
    expect(connectionExample("node", "key", endpoint, { ...fixture, contract: "old" })).toBeUndefined();
    expect(connectionExample("node", "key", endpoint, { ...fixture, requests: { ...fixture.requests, trace_memory: undefined } })).toBeUndefined();
  });
});
