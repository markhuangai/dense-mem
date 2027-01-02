import { FormEvent, ReactNode, useEffect, useMemo, useState } from "react";
import { Check, KeyRound, RefreshCw, ShieldCheck, X } from "lucide-react";
import { Button } from "../ui/primitives/button";
import { Input } from "../ui/primitives/input";
import { Label } from "../ui/primitives/label";
import { Brand, LoadingState } from "../ui/components";
import { DenseMemMark } from "../ui/motion";
import type { ThemeName } from "../ui/theme";
import {
  ApiError,
  OAUTH_DENIAL_MESSAGE,
  OAuthConsentApi,
  OAuthConsentRequest,
  OAuthKeyPreview,
  OAuthRedirect,
  OAuthSSOConsent,
  OAuthTeamSharedAccess,
  oauthSSOStartUrl,
} from "./api";

const INVALID_REQUEST_MESSAGE = "This authorization request is invalid or has expired. Return to your application and start the connection again.";
const INVALID_KEY_MESSAGE = "This team key was not accepted.";
const SSO_ENDED_MESSAGE = "Your SSO session has ended. Sign in again to continue.";
const SSO_CHECK_MESSAGE = "Your SSO session could not be checked. Sign in again or use a team key.";
const RATE_LIMITED_MESSAGE = "Too many attempts. Wait a moment, then try again.";

type Method = "team_key" | "sso";

export function OAuthAuthorizePage({
  basePath,
  requestId,
  theme,
  themeMenu,
  onRedirect = (url) => window.location.assign(url),
}: {
  basePath: string;
  requestId: string;
  theme: ThemeName;
  themeMenu?: ReactNode;
  onRedirect?: (url: string) => void;
}) {
  const api = useMemo(() => new OAuthConsentApi(basePath, requestId), [basePath, requestId]);
  const [attempt, setAttempt] = useState(0);
  const [request, setRequest] = useState<OAuthConsentRequest | null>(null);
  const [invalid, setInvalid] = useState(!requestId);
  const [loadError, setLoadError] = useState("");
  // While a provider-backed request checks for an SSO session, the team-key form would flash before the SSO view.
  const [checkingSSO, setCheckingSSO] = useState(false);
  const [identity, setIdentity] = useState<OAuthSSOConsent | null>(null);
  const [method, setMethod] = useState<Method>("team_key");
  const [teamKey, setTeamKey] = useState("");
  const [preview, setPreview] = useState<OAuthKeyPreview | null>(null);
  const [selectedTeamId, setSelectedTeamId] = useState("");
  const [busy, setBusy] = useState(false);
  const [actionError, setActionError] = useState("");
  const [redirecting, setRedirecting] = useState(false);

  useEffect(() => {
    if (!requestId) return;
    let active = true;
    async function load() {
      setLoadError("");
      setCheckingSSO(false);
      let loaded: OAuthConsentRequest;
      try {
        loaded = await api.load();
      } catch (err) {
        if (!active) return;
        if (statusOf(err) === 400) setInvalid(true);
        else setLoadError(errorText(err));
        return;
      }
      if (!active) return;
      setRequest(loaded);
      if (loaded.sso_providers.length === 0) return;
      setCheckingSSO(true);
      try {
        const signedIn = await api.ssoIdentity();
        if (!active) return;
        setIdentity(signedIn);
        setMethod("sso");
        setSelectedTeamId(signedIn.teams.length === 1 ? signedIn.teams[0].team_id : "");
      } catch (err) {
        if (!active) return;
        const status = statusOf(err);
        if (status === 400) setInvalid(true);
        // A signed-in identity that cannot authorize this request gets the uniform denial.
        else if (status === 403) setActionError(OAUTH_DENIAL_MESSAGE);
        else if (status !== 401) setActionError(SSO_CHECK_MESSAGE);
      } finally {
        if (active) setCheckingSSO(false);
      }
    }
    void load();
    return () => { active = false; };
  }, [api, requestId, attempt]);

  async function run(action: () => Promise<void>, unauthorizedMessage: string, onUnauthorized?: () => void) {
    setBusy(true);
    setActionError("");
    try {
      await action();
    } catch (err) {
      const status = statusOf(err);
      if (status === 400) {
        setInvalid(true);
      } else if (status === 401) {
        onUnauthorized?.();
        setActionError(unauthorizedMessage);
      } else if (status === 403) {
        setActionError(OAUTH_DENIAL_MESSAGE);
      } else if (status === 429) {
        setActionError(RATE_LIMITED_MESSAGE);
      } else {
        setActionError(errorText(err));
      }
    } finally {
      setBusy(false);
    }
  }

  function finish(result: OAuthRedirect) {
    setTeamKey("");
    setPreview(null);
    setRedirecting(true);
    onRedirect(result.redirect_url);
  }

  async function verifyKey(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const key = teamKey.trim();
    if (!key) {
      setActionError("Enter a team key.");
      return;
    }
    await run(async () => setPreview(await api.previewKey(key)), INVALID_KEY_MESSAGE);
  }

  function switchMethod(next: Method) {
    setMethod(next);
    setActionError("");
  }

  const signedInAs = identity ? identity.display_name || identity.email : "";
  let panel: ReactNode;
  if (invalid) {
    panel = <>
      <div><h2>Request unavailable</h2></div>
      <div className="banner error" role="alert">{INVALID_REQUEST_MESSAGE}</div>
    </>;
  } else if (loadError) {
    panel = <>
      <div><h2>Request unavailable</h2></div>
      <div className="banner error" role="alert">{loadError}</div>
      <Button variant="outline" className="ghost-button" type="button" onClick={() => setAttempt((value) => value + 1)}>
        <RefreshCw size={17} aria-hidden="true" />
        Try again
      </Button>
    </>;
  } else if (!request || checkingSSO) {
    panel = <LoadingState label="Loading authorization request" compact />;
  } else if (redirecting) {
    panel = <>
      <div><h2>Returning to {request.client.client_name}</h2></div>
      <LoadingState label="Returning to the application" compact />
    </>;
  } else {
    const ssoView = method === "sso" && identity !== null;
    panel = <>
      {ssoView ? <>
        <div>
          <h2>Choose a team</h2>
          <p className="section-subtitle">Signed in as {signedInAs}{identity.display_name && identity.email ? ` (${identity.email})` : ""}</p>
        </div>
        {identity.teams.length === 0 ? <div className="banner error" role="alert">{OAUTH_DENIAL_MESSAGE}</div> : (
          <fieldset className="credential-list-items">
            <legend>Team for this connection</legend>
            {identity.teams.map((team) => (
              <label className="interactive-card credential-list-item" key={team.team_id}>
                <input
                  type="radio"
                  name="oauth-team"
                  value={team.team_id}
                  checked={selectedTeamId === team.team_id}
                  disabled={busy}
                  onChange={() => setSelectedTeamId(team.team_id)}
                />
                <span>{team.team_name}</span>
                <small>{roleLabel(team.role)} · {scopesLabel(team.scopes)} · Team memory: {teamSharedLabel(team.team_shared_access)}</small>
              </label>
            ))}
          </fieldset>
        )}
        <div className="button-row">
          <Button variant="default" className="primary-button" type="button" disabled={busy || !selectedTeamId}
            onClick={() => void run(async () => finish(await api.approveWithSSO(selectedTeamId)), SSO_ENDED_MESSAGE, () => { setIdentity(null); setMethod("team_key"); })}>
            <Check size={17} aria-hidden="true" />
            Connect
          </Button>
          <Button variant="outline" className="ghost-button" type="button" disabled={busy} onClick={() => switchMethod("team_key")}>
            Use another account / team key
          </Button>
        </div>
      </> : <>
        <div>
          <h2>Authorize with a team key</h2>
          <p className="section-subtitle">The key is verified for this request only. It is not saved in this browser.</p>
        </div>
        <form onSubmit={verifyKey}>
          <Label htmlFor="oauth-team-key">Team key</Label>
          <Input
            id="oauth-team-key"
            type="password"
            autoComplete="off"
            spellCheck={false}
            value={teamKey}
            disabled={busy}
            onChange={(event) => { setTeamKey(event.target.value); setPreview(null); }}
          />
          <Button variant="outline" className="ghost-button" type="submit" disabled={busy}>
            <KeyRound size={17} aria-hidden="true" />
            Verify key
          </Button>
        </form>
        {preview && <>
          <dl className="key-detail-grid" aria-label="Access preview">
            <div><dt>Team</dt><dd>{preview.team_name}</dd></div>
            <div><dt>Credential</dt><dd>{preview.credential_name}</dd></div>
            <div><dt>Role</dt><dd>{roleLabel(preview.role)}</dd></div>
            <div><dt>Scopes</dt><dd>{scopesLabel(preview.scopes)}</dd></div>
            <div><dt>This key’s own notes</dt><dd>{preview.private_memory ? "Read/write" : "No access"}</dd></div>
            <div><dt>Team memory in {preview.team_name}</dt><dd>{teamSharedLabel(preview.team_shared_access)}</dd></div>
            {preview.personal && <div><dt>Key owner’s private {preview.team_name} notes</dt><dd>{preview.read_owner_notes ? "Read only" : "No access"}</dd></div>}
          </dl>
          {preview.personal && <p>The owner can change this access for connected apps without reconnecting.</p>}
          <Button variant="default" className="primary-button" type="button" disabled={busy}
            onClick={() => void run(async () => finish(await api.approveWithTeamKey(teamKey.trim(), preview.preview_id)), INVALID_KEY_MESSAGE, () => setPreview(null))}>
            <Check size={17} aria-hidden="true" />
            Connect
          </Button>
        </>}
        {identity && (
          <Button variant="outline" className="ghost-button" type="button" disabled={busy} onClick={() => switchMethod("sso")}>
            Continue as {signedInAs}
          </Button>
        )}
        {request.sso_unavailable && (
          <p role="alert">Company sign-in is temporarily unavailable. Try again later or use a team key.</p>
        )}
        {request.sso_providers.length > 0 && (
          <div className="sso-provider-list" role="group" aria-label="Sign in with SSO">
            {request.sso_providers.map((provider) => (
              <Button asChild variant="outline" className="ghost-button" key={provider.id}>
                <a href={oauthSSOStartUrl(basePath, provider.id, requestId)}>
                  <ShieldCheck size={17} aria-hidden="true" />
                  Sign in with {provider.name}
                </a>
              </Button>
            ))}
          </div>
        )}
      </>}
      {actionError && <div className="banner error" role="alert">{actionError}</div>}
      <Button variant="ghost" className="ghost-button" type="button" disabled={busy}
        onClick={() => void run(async () => finish(await api.deny()), OAUTH_DENIAL_MESSAGE)}>
        <X size={17} aria-hidden="true" />
        Deny
      </Button>
    </>;
  }

  return (
    <main className="auth-shell" data-theme={theme}>
      <div className="auth-brand"><Brand title="Dense-Mem Knowledge" icon={<DenseMemMark />} />{themeMenu}</div>
      <div className="auth-layout">
        <section className="auth-introduction" aria-label="Connection request">
          <h1>{request ? `Connect ${request.client.client_name}` : "Connect an application"}</h1>
          <p>Approve only applications you trust. This connection can use one team's memory with the access shown here.</p>
          {request && !invalid && <ConsentDetails request={request} />}
        </section>
        <section className="auth-panel" aria-label="Authorize connection">{panel}</section>
      </div>
      <p className="auth-footer">Dense-Mem · Evidence with context</p>
    </main>
  );
}

function ConsentDetails({ request }: { request: OAuthConsentRequest }) {
  return (
    <dl className="key-detail-grid" aria-label="Connection details">
      <div>
        <dt>Application</dt>
        <dd>{request.client.client_name}{request.client.registration_kind === "cimd" && <><br /><code>{request.client.client_id}</code></>}</dd>
      </div>
      <div><dt>Returns to</dt><dd>{redirectTarget(request.client.redirect_uri)}</dd></div>
      <div><dt>Resource</dt><dd><code>{request.resource}</code></dd></div>
      {request.connection_alias && <div><dt>Connection alias</dt><dd><code>{request.connection_alias}</code></dd></div>}
      <div>
        <dt>Team</dt>
        <dd>From your team key or SSO selection</dd>
      </div>
      <div><dt>Requested access</dt><dd>{request.requested_scopes.length > 0 ? request.requested_scopes.join(", ") : "Your available access"}</dd></div>
    </dl>
  );
}

function redirectTarget(uri: string): string {
  try {
    const url = new URL(uri);
    return url.host || url.protocol.replace(/:$/, "");
  } catch {
    return uri;
  }
}

function roleLabel(role: string): string {
  return role === "manager" ? "Manager" : "Member";
}

function scopesLabel(scopes: string[]): string {
  return scopes.length > 0 ? scopes.join(", ") : "none";
}

function teamSharedLabel(access: OAuthTeamSharedAccess): string {
  if (access === "write") return "Team read/write";
  if (access === "read") return "Team-read-only";
  return "No access";
}

function statusOf(error: unknown): number {
  return error instanceof ApiError ? error.status : 0;
}

function errorText(error: unknown): string {
  return error instanceof Error && error.message ? error.message : "Request failed.";
}
