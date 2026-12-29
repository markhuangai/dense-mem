import type { OnboardingConnection } from "../onboarding-types";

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
  raw: string, mount: string, purpose: "connection" | "url-only" | "configured-copy" | "configured-prefix-copy" = "connection",
): string | undefined {
  try {
    const url = new URL(raw);
    if (url.username || url.password || raw.includes("?") || raw.includes("#")) return;
    const literalLoopback = /^127(?:\.\d{1,3}){3}$/.test(url.hostname) || url.hostname === "[::1]";
    // Browser URL serialization renders IPv4-mapped loopback as hexadecimal IPv6.
    const copyOnlyLocal = purpose !== "connection" && (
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
