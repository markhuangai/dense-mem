import { useCallback, useRef, useState } from "react";
import { Button } from "../ui/primitives/button";
import { Input } from "../ui/primitives/input";
import { NativeSelect } from "../ui/primitives/native-select";
import { OnboardingSteps, useOnboardingRead } from "../ui/onboarding";
import { MemoryAccessSummary } from "../credentialPermissions";
import { writeClipboardText } from "../ui/components";
import type { UserApi } from "./api";
import { portalBasePath } from "./api";
import { checkedResources, connectionExample, integrationClients, safeMCPResource } from "./connection-examples";
import type { ConnectionAuth, IntegrationClient } from "./connection-examples";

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
  const snippetFallback = useRef<HTMLDivElement>(null);
  const [copied, setCopied] = useState<{ text: string; ok: boolean }>();
  const [client, setClient] = useState<IntegrationClient>("node");
  const [auth, setAuth] = useState<ConnectionAuth>("key");
  const [named, setNamed] = useState(false);
  const endpoint = named ? resources?.named : resources?.primary;
  const code = value && endpoint && (auth === "key" || resources?.allowOAuth) ? connectionExample(client, auth, endpoint, value.connection) : undefined;
  const install = integrationClients.find((option) => option.id === client)?.install;
  const urlLabel = copied?.text === visibleURL && copied?.ok ? "MCP URL copied" : "Copy MCP URL";

  return <section aria-label="Connection setup" className="min-w-0">
    <div role="group" aria-label="Your memory access">
      <h3>Your memory access</h3>
      {value ? <MemoryAccessSummary access={value.memory_access} /> : <p>{failed ? "Current memory access unavailable." : "Checking current memory access…"}</p>}
    </div>
    <h3>MCP URL</h3>
    {visibleURL && <><code aria-label="MCP URL" className="break-all">{visibleURL}</code><Input ref={urlCopyFallback} className="sr-only" value={visibleURL} readOnly tabIndex={-1} aria-hidden="true" />
      <Button variant="outline" size="sm" type="button" className="mt-3" aria-label={urlLabel} disabled={!copyURL}
        onClick={async () => { if (copyURL) setCopied({ text: copyURL, ok: await writeClipboardText(copyURL, urlCopyFallback.current) }); }}>{urlLabel === "MCP URL copied" ? "Copied" : "Copy MCP URL"}</Button></>}
    {value && !resources?.copyURL && <p>No verified configuration to copy. Check the public settings and refresh.</p>}
    {failed && preview && <p className="form-meta">This URL comes from your signed-in session. Current connection settings could not be verified.</p>}
    {browserKeyURL && <p className="form-meta">This browser address supports a directly configured API key. Set the public base URL in Control to enable MCP discovery.</p>}
    {resources?.copyURL && !resources.primary && !configuredPrefixCopy && <p className="form-meta">{resources.copyURL.startsWith("https:")
      ? "You can copy this MCP URL. Runnable examples don't support this hostname spelling."
      : "Runnable client examples require HTTPS or a literal loopback IP address."}</p>}
    {resources?.primary && resources.named && <><code aria-label="MCP connection alias URL">{resources.primary + "/c/<alias>"}</code>
      <p className="form-meta">
        A path does not grant access.
        {resources.allowOAuth && value?.connection.oauth_mode === "builtin"
          && " Each alias signs in separately for one team. Use an access token issued for that exact resource."}
        {resources.allowOAuth && value?.connection.oauth_mode === "external"
          && " Use an access token from your configured issuer with the required MCP audience and scopes. A named path does not create a separate audience."}
      </p></>}
    {failed ? <><p role="alert">Setup status unavailable. Existing administration is still available.</p><Button variant="outline" type="button" onClick={retry}>Retry setup status</Button></>
      : !value ? <p role="status">Checking setup…</p> : <>
      <OnboardingSteps steps={value.steps} />
      {value.can_manage_team && <p><a onClick={onClose} href="?section=team">Open ordinary team administration</a> to manage member credentials.</p>}
      {(value.can_rotate_key || value.can_manage_personal) && canShowCredential && <p><a onClick={onClose} href="?section=credential">Open My credentials</a> for existing credential tools.</p>}
      {resources?.primary && <>
        <h3 className="mt-4 font-semibold">Runnable client examples</h3>
        <p className="form-meta">Use a credential that allows the selected client’s tools. For OAuth, supply your own access token and check its audience, scopes, expiry and rotation. Never paste a credential into the sample.</p>
        <div className="grid gap-2 sm:grid-cols-3">
          <label>Client <NativeSelect aria-label="Integration client" value={client} onChange={(event) => { setClient(event.target.value as IntegrationClient); setCopied(undefined); }}>{integrationClients.map((option) => <option key={option.id} value={option.id}>{option.name}</option>)}</NativeSelect></label>
          <label>Authorization <NativeSelect aria-label="Integration authorization" value={auth} onChange={(event) => { setAuth(event.target.value as ConnectionAuth); setCopied(undefined); }}>
            <option value="key">Static API key</option><option value="oauth" disabled={!resources.allowOAuth}>Caller OAuth access token</option></NativeSelect></label>
          <label>Resource <NativeSelect aria-label="Integration resource" value={named ? "named" : "default"} onChange={(event) => { setNamed(event.target.value === "named"); setCopied(undefined); }}>
            <option value="default">Default</option><option value="named" disabled={!resources.named}>Named</option></NativeSelect></label>
        </div>
        {code ? <>
          <p className="form-meta">
            {install}. Supply {auth === "key" ? "DENSEMEM_API_KEY" : "DENSEMEM_OAUTH_ACCESS_TOKEN"} in the process environment.
            {(client === "node" || client === "python") && value.connection.requests.remember
              && " For permitted Remember writes, set and retain DENSEMEM_REMEMBER_KEY."}
            {client !== "langchain" && value.connection.requests.ingest_session
              && " For permitted session intake, set and retain DENSEMEM_SESSION_KEY. Use a different key for each operation."}
            {(client === "node" || client === "python") && (value.connection.requests.remember || value.connection.requests.ingest_session)
              && " Remember and session intake require private write access."}
            {client === "adk" && value.connection.requests.ingest_session
              && " Session intake requires private write access."}
            {client === "langchain"
              ? " This example only reads. Add matching Evidence visible to this same credential first."
              : " If intake or Remember does not provide a match, use matching Evidence already visible to this same credential."}
          </p>
          <div ref={snippetFallback}><pre tabIndex={0} className="my-2 max-h-60 max-w-full overflow-auto whitespace-pre rounded-md border p-2"><code data-testid="onboarding-copy-text">{code}</code></pre></div>
          <Button variant="outline" type="button" onClick={async () => setCopied({ text: code, ok: await writeClipboardText(code, snippetFallback.current) })}>Copy client example</Button>
          {copied?.text === code && copied.ok && <span role="status"> Client example copied.</span>}
        </> : <p>There is no runnable example for this selection with the current verified portal access.</p>}
      </>}
    </>}
    {copied && !copied.ok && (copied.text === code || copied.text === visibleURL) && <p role="alert">
      {copied.text === code
        ? "Could not copy the client example. Select the code above and copy it manually."
        : "Could not copy the MCP URL. Select the displayed URL and copy it manually."}
    </p>}
  </section>;
}
