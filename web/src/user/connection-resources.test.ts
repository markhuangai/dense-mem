import { describe, expect, it } from "vitest";
import { checkedResources, safeMCPResource } from "./connection-resources";
import type { OnboardingConnection } from "../onboarding-types";

const endpoint = "https://memory.example.test/lab/mcp";
const fixture: OnboardingConnection = {
  resource: endpoint, named_resource: endpoint + "/c/dense-mem-setup",
  allow_browser_key_fallback: false, oauth_mode: "builtin", allow_oauth: true,
};

describe("onboarding connection resources", () => {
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
    "copies the exact configured default HTTPS URL for %s without enabling aliases or OAuth",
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

  it("copies the exact mounted IPv4-mapped loopback URL without enabling aliases or OAuth", () => {
    const primary = "http://[::ffff:127.0.0.1]/lab/mcp";
    const connection = { ...fixture, resource: primary, named_resource: primary + "/c/setup" };
    const origin = "https://portal.example.test";
    expect(checkedResources(connection, "/lab", origin)).toEqual({
      copyURL: primary, primary: undefined, named: undefined, allowOAuth: false,
    });
    expect(safeMCPResource("http://[::ffff:192.0.2.1]/lab/mcp", "/lab", "url-only")).toBeUndefined();
  });

  it("allows the exact HTTP localhost URL to copy without offering aliases or OAuth", () => {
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
});
