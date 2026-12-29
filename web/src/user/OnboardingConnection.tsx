import { useCallback, useRef, useState } from "react";
import { Button } from "../ui/primitives/button";
import { Input } from "../ui/primitives/input";
import { OnboardingSteps, useOnboardingRead } from "../ui/onboarding";
import { MemoryAccessSummary } from "../credentialPermissions";
import { writeClipboardText } from "../ui/components";
import type { UserApi } from "./api";
import { portalBasePath } from "./api";
import { checkedResources, safeMCPResource } from "./connection-resources";

export function OnboardingConnection({ api, ordinaryBase, canShowCredential, onClose }: {
  api: UserApi; ordinaryBase: string; canShowCredential: boolean; onClose: () => void;
}) {
  const load = useCallback((signal: AbortSignal) => api.onboarding(signal), [api]);
  const { value, failed, retry } = useOnboardingRead(load);
  const mount = portalBasePath();
  const origin = window.location.origin;
  const configuredPrefixCopy = value?.steps.some((step) =>
    step.id === "ingress" && step.state === "unverified" && step.reason === "public_prefix_copy_only");
  const resources = value && checkedResources(value.connection, mount, origin, configuredPrefixCopy);
  // Only an authenticated session's configured base can supply a URL after
  // a failed read. A successful response, even a withholding one, takes priority.
  const sessionURL = !value && ordinaryBase ? ordinaryBase + "/mcp" : undefined;
  const preview = sessionURL && (safeMCPResource(sessionURL, mount, "configured-copy")
    ?? (failed ? safeMCPResource(sessionURL, mount, "configured-prefix-copy") : undefined));
  const visibleURL = resources?.copyURL ?? preview;
  const copyURL = resources?.copyURL ?? (failed ? preview : undefined);
  const browserKeyURL = resources?.copyURL && value?.connection.allow_browser_key_fallback && value.connection.resource === undefined;
  const urlCopyFallback = useRef<HTMLInputElement>(null);
  const [copied, setCopied] = useState<{ text: string; ok: boolean }>();
  const steps = value?.steps.map((step) => {
    // Older servers refer to a client program that this dialog no longer generates.
    if (step.id === "client_installation" && step.reason === "installation_not_checked" && step.next_action.includes("selected example")) {
      return { ...step, next_action: "Use a remote MCP client with Streamable HTTP. No Dense-Mem package is required." };
    }
    if (step.id === "oauth" && step.state === "configured" && !resources?.allowOAuth) {
      return { ...step, next_action: "OAuth is configured, but this address could not be verified for sign-in." };
    }
    return step;
  });
  const urlLabel = copied?.text === visibleURL && copied?.ok ? "MCP URL copied" : "Copy MCP URL";

  return <section aria-label="Connection setup" className="min-w-0">
    <h3>MCP URL</h3>
    {visibleURL && <><code aria-label="MCP URL" className="break-all">{visibleURL}</code><Input ref={urlCopyFallback} className="sr-only" value={visibleURL} readOnly tabIndex={-1} aria-hidden="true" />
      <Button variant="outline" size="sm" type="button" className="mt-3" aria-label={urlLabel} disabled={!copyURL}
        onClick={async () => { if (copyURL) setCopied({ text: copyURL, ok: await writeClipboardText(copyURL, urlCopyFallback.current) }); }}>{urlLabel === "MCP URL copied" ? "Copied" : "Copy MCP URL"}</Button></>}
    {value && !resources?.copyURL && <p>No verified configuration to copy. Check the public settings and refresh.</p>}
    {failed && preview && <p className="form-meta">This URL comes from your signed-in session. Current connection settings could not be verified.</p>}
    {browserKeyURL && <p className="form-meta">This browser address supports a directly configured API key. Set the public base URL in Control to enable MCP discovery.</p>}
    {copied && !copied.ok && copied.text === visibleURL && <p role="alert">
      Could not copy the MCP URL. Select the displayed URL and copy it manually.
    </p>}
    {resources?.copyURL && !resources.primary && !configuredPrefixCopy && <p className="form-meta">
      {resources.copyURL.startsWith("https:")
        ? "Copy only the default URL for this hostname spelling. Keep the escaped characters exactly as shown."
        : "Copy only the default URL for this local address. Use it on the server machine."}
    </p>}
    {resources?.primary && <>
      <p className="form-meta">
        {resources.allowOAuth ? "Sign in with OAuth if your client supports it, or use an API key. " : "Use an API key. "}
        Store the bearer credential in your client’s secure settings. Check scopes, expiry and rotation.
        Never use a portal cookie, refresh token or Control token.
      </p>
      <p className="form-meta">
        A path does not grant access.
        {resources.allowOAuth && value?.connection.oauth_mode === "builtin"
          && " Each alias signs in separately for one team. Use an access token issued for that exact resource."}
        {resources.allowOAuth && value?.connection.oauth_mode === "external"
          && " Use an access token from your configured issuer with the required MCP audience and scopes. A named path does not create a separate audience."}
      </p>
      {resources.named && <details className="mt-3">
        <summary>Named connection</summary>
        <p className="form-meta">If your client needs a separate address, use this named URL or choose your own alias.</p>
        <code className="break-all" aria-label="Named MCP URL">{resources.named}</code>
        <code className="break-all" aria-label="MCP connection alias URL">{resources.primary + "/c/<alias>"}</code>
      </details>}
    </>}
    <p className="my-3 flex flex-wrap gap-x-4 gap-y-1">
      <a href="https://markhuang.ai/docs/dense-mem/guides/mcp-clients" rel="noreferrer" target="_blank">MCP Clients</a>
      <a href="https://markhuang.ai/docs/dense-mem/guides/framework-integrations" rel="noreferrer" target="_blank">Framework Integrations</a>
    </p>
    <div role="group" aria-label="Your memory access">
      <h3>Your memory access</h3>
      {value ? <MemoryAccessSummary access={value.memory_access} /> : <p>{failed ? "Current memory access unavailable." : "Checking current memory access…"}</p>}
    </div>
    {failed ? <><p role="alert">Setup status unavailable. Existing administration is still available.</p><Button variant="outline" type="button" onClick={retry}>Retry setup status</Button></>
      : !value ? <p role="status">Checking setup…</p> : <>
      <OnboardingSteps steps={steps ?? []} />
      {value.can_manage_team && <p><a onClick={onClose} href="?section=team">Open ordinary team administration</a> to manage member credentials.</p>}
      {(value.can_rotate_key || value.can_manage_personal) && canShowCredential && <p><a onClick={onClose} href="?section=credential">Open My credentials</a> for existing credential tools.</p>}
    </>}
  </section>;
}
