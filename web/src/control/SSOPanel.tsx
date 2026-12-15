import { Tabs, TabsContent, TabsList, TabsTrigger } from "../ui/primitives/tabs";
import { useConfirmation } from "../ui/confirmation";
import { useUnsavedChanges, useViewTransition } from "../ui/navigation";
import { Button } from "../ui/primitives/button";
import { Table, TableHeader, TableRow, TableHead, TableBody, TableCell } from "../ui/primitives/table";
import { Label } from "../ui/primitives/label";
import { Input } from "../ui/primitives/input";
import { NativeSelect, NativeSelectOption } from "../ui/primitives/native-select";
import { Switch } from "../ui/primitives/switch";
import { Checkbox } from "../ui/primitives/checkbox";
import { FormEvent, useCallback, useEffect, useRef, useState } from "react";
import { Check, Pencil, Plus, RefreshCw, Trash2 } from "lucide-react";
import {
  ApiError,
  ControlApi,
  ControlOAuthGrant,
  ControlOAuthGrantPage,
  MembershipRole,
  SSOGroupMapping,
  SSOGroupMappingInput,
  SSOProvider,
  SSOProviderInput,
  Team,
} from "../api";
import { FieldRow, LoadingState, SectionHeading, writeClipboardText } from "../ui/components";
import { DirectoryAutomationPanel } from "./DirectoryAutomationPanel";
import { formatDate, membershipGrantLabel, membershipRoleLabel, readError, shortId } from "./utils";

const OAUTH_GRANT_PAGE_SIZE = 50;

function lastOAuthGrantPageOffset(total: number): number {
  return Math.max(0, Math.ceil(total / OAUTH_GRANT_PAGE_SIZE) - 1) * OAUTH_GRANT_PAGE_SIZE;
}

export function SSOPanel({ api, teams }: { api: ControlApi; teams: Team[] }) {
  const confirm = useConfirmation();
  const transition = useViewTransition();
  const [activeTab, setActiveTab] = useState("providers");
  const [providers, setProviders] = useState<SSOProvider[]>([]);
  const [selectedProviderId, setSelectedProviderId] = useState("");
  const [mappings, setMappings] = useState<SSOGroupMapping[]>([]);
  const [providerDraft, setProviderDraft] = useState<SSOProviderInput>(() => emptyProviderInput());
  const [mappingDraft, setMappingDraft] = useState<SSOGroupMappingInput>(() => emptyMappingInput(teams[0]?.id ?? ""));
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const selectedProviderIdRef = useRef("");
  const mappingsRequestId = useRef(0);
  const selectedProvider = providers.find((provider) => provider.id === selectedProviderId) ?? null;

  useUnsavedChanges(JSON.stringify(providerDraft) !== JSON.stringify(selectedProvider ? providerToInput(selectedProvider) : emptyProviderInput()) || JSON.stringify(mappingDraft) !== JSON.stringify(emptyMappingInput(mappingDraft.team_id)));

  const loadMappings = useCallback(async (providerId: string) => {
    const requestId = mappingsRequestId.current + 1;
    mappingsRequestId.current = requestId;
    setMappings([]);
    if (!providerId) {
      return;
    }
    setError("");
    try {
      const items = await api.listSSOGroupMappings(providerId);
      if (mappingsRequestId.current === requestId && selectedProviderIdRef.current === providerId) {
        setMappings(items);
      }
    } catch (err) {
      if (mappingsRequestId.current === requestId) {
        setError(readError(err));
      }
    }
  }, [api]);

  // Selecting another provider resets both drafts. keepDraft leaves the provider
  // draft alone when the selection does not change, so deleting another
  // provider keeps unsaved edits.
  const selectProvider = useCallback((providerId: string, items: SSOProvider[], keepDraft = false) => {
    const changed = providerId !== selectedProviderIdRef.current;
    if (changed) setMappingDraft((current) => emptyMappingInput(current.team_id));
    if (changed || !keepDraft) {
      const provider = items.find((item) => item.id === providerId);
      setProviderDraft(provider ? providerToInput(provider) : emptyProviderInput());
    }
    selectedProviderIdRef.current = providerId;
    setSelectedProviderId(providerId);
    void loadMappings(providerId);
  }, [loadMappings]);

  const loadProviders = useCallback(async (nextSelectedId = "", keepDraft = false) => {
    setLoading(true);
    setError("");
    try {
      const items = await api.listSSOProviders();
      setProviders(items);
      const selected = nextSelectedId || selectedProviderIdRef.current || items[0]?.id || "";
      selectProvider(items.some((item) => item.id === selected) ? selected : items[0]?.id ?? "", items, keepDraft);
    } catch (err) {
      setError(readError(err));
    } finally {
      setLoading(false);
    }
  }, [api, selectProvider]);

  useEffect(() => {
    void loadProviders();
  }, [loadProviders]);

  useEffect(() => {
    setMappingDraft((current) => ({ ...current, team_id: current.team_id || teams[0]?.id || "" }));
  }, [teams]);

  async function saveProvider(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setLoading(true);
    setError("");
    try {
      const saved = selectedProvider
        ? await api.updateSSOProvider(selectedProvider.id, providerDraft)
        : await api.createSSOProvider(providerDraft);
      await loadProviders(saved.id);
    } catch (err) {
      setError(readError(err));
    } finally {
      setLoading(false);
    }
  }

  async function deleteProvider(providerId: string) {
    if (!await confirm({ title: "Delete?", description: "Delete this SSO provider and its mappings?", confirmLabel: "Delete", destructive: true })) {
      return;
    }
    setLoading(true);
    setError("");
    try {
      await api.deleteSSOProvider(providerId);
      await loadProviders("", true);
    } catch (err) {
      setError(readError(err));
    } finally {
      setLoading(false);
    }
  }

  async function saveMapping(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!selectedProviderId) {
      setError("SSO provider is required.");
      return;
    }
    setLoading(true);
    setError("");
    try {
      const providerId = selectedProviderIdRef.current;
      await api.createSSOGroupMapping(providerId, mappingDraft);
      setMappingDraft(emptyMappingInput(mappingDraft.team_id));
      if (selectedProviderIdRef.current === providerId) {
        await loadMappings(providerId);
      }
    } catch (err) {
      setError(readError(err));
    } finally {
      setLoading(false);
    }
  }

  async function deleteMapping(mappingId: string) {
    const providerId = selectedProviderIdRef.current;
    if (!providerId || !await confirm({ title: "Delete?", description: "Delete this group mapping?", confirmLabel: "Delete", destructive: true })) {
      return;
    }
    setLoading(true);
    setError("");
    try {
      await api.deleteSSOGroupMapping(providerId, mappingId);
      if (selectedProviderIdRef.current === providerId) {
        await loadMappings(providerId);
      }
    } catch (err) {
      setError(readError(err));
    } finally {
      setLoading(false);
    }
  }

  return (
    <Tabs value={activeTab} onValueChange={setActiveTab} className="panel-tabs">
      <SectionHeading title="Identity & access" subtitle={selectedProvider ? `Provider: ${selectedProvider.name}` : "Manage sign-in providers, group mappings, and directory provisioning."} />
      <TabsList aria-label="Identity and access sections"><TabsTrigger value="providers">Providers</TabsTrigger><TabsTrigger value="mappings">Mappings</TabsTrigger><TabsTrigger value="directory">Directory provisioning</TabsTrigger><TabsTrigger value="oauth">OAuth connections</TabsTrigger></TabsList>
      {/* Shown above the tabs so provider and mapping errors stay visible on every tab. */}
      {error && <div className="banner error" role="alert">{error}</div>}
      <TabsContent value="providers" forceMount hidden={activeTab !== "providers"}><section className="surface">
        <SectionHeading
          title="SSO providers"
          meta={providers.length}
          actions={(
            <div className="button-row">
              <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label="Refresh SSO providers" onClick={() => void transition(() => loadProviders())}>
                <RefreshCw size={16} aria-hidden="true" />
              </Button>
              <Button variant="outline"
                className="ghost-button"
                type="button"
                onClick={() => void transition(() => selectProvider("", providers))}
              >
                <Plus size={16} aria-hidden="true" />
                New
              </Button>
            </div>
          )}
        />
        <div className="table-wrap sso-provider-table-wrap">
          <Table className="data-table">
            <TableHeader>
              <TableRow>
                <TableHead>Name</TableHead>
                <TableHead>Kind</TableHead>
                <TableHead>Issuer</TableHead>
                <TableHead>Status</TableHead>
                <TableHead className="actions-cell">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {providers.map((provider) => (
                <TableRow key={provider.id}>
                  <TableCell>{provider.name}</TableCell>
                  <TableCell>{provider.kind}</TableCell>
                  <TableCell><code>{provider.issuer_url}</code></TableCell>
                  <TableCell><span className={provider.enabled ? "status-pill neutral" : "status-pill warning"}>{provider.enabled ? "enabled" : "disabled"}</span></TableCell>
                  <TableCell className="actions-cell">
                    <div className="button-row">
                      <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label={`Edit ${provider.name}`} onClick={() => void transition(() => selectProvider(provider.id, providers))}>
                        <Pencil size={16} aria-hidden="true" />
                      </Button>
                      {/* Only deleting the selected provider discards its draft, so only that path asks first. */}
                      <Button variant="ghost-destructive" size="icon" className="icon-button" type="button" aria-label={`Delete ${provider.name}`} onClick={() => void (provider.id === selectedProviderId ? transition(() => deleteProvider(provider.id)) : deleteProvider(provider.id))}>
                        <Trash2 size={16} aria-hidden="true" />
                      </Button>
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
        {providerDraft.kind === "azure_ad" && <EntraSetup api={api} />}
        <SSOProviderForm key={selectedProviderId || "new"} draft={providerDraft} renewalSource={selectedProvider?.renewal_source} busy={loading} onChange={setProviderDraft} onSubmit={saveProvider} />
      </section></TabsContent>

      <TabsContent value="mappings" forceMount hidden={activeTab !== "mappings"}><section className="surface">
        <SectionHeading title="Group mappings" meta={mappings.length} />
        {selectedProvider ? (
          <>
            {selectedProvider.kind === "azure_ad" && <p className="form-meta">Enter the Entra security group’s Object ID. Choose the team and role the group should receive, then add the enabled mapping.</p>}
            <SSOMappingForm teams={teams} draft={mappingDraft} busy={loading} onChange={setMappingDraft} onSubmit={saveMapping} />
            <SSOMappingTable mappings={mappings} onDelete={(mappingId) => void deleteMapping(mappingId)} />
          </>
        ) : (
          <div className="table-placeholder">No SSO provider selected</div>
        )}
      </section></TabsContent>

      <TabsContent value="directory" forceMount hidden={activeTab !== "directory"}>
	      {selectedProvider && <DirectoryAutomationPanel key={selectedProvider.id} api={api} provider={selectedProvider} teams={teams} />}
      {!selectedProvider && <div className="table-placeholder">Select a provider in Providers to configure directory provisioning.</div>}
      </TabsContent>

      <TabsContent value="oauth"><OAuthConnectionsPanel api={api} teams={teams} /></TabsContent>
    </Tabs>
  );
}

function EntraSetup({ api }: { api: ControlApi }) {
  const [setup, setSetup] = useState<{ callback: string; portal: string } | null>(null);
  const [error, setError] = useState("");
  const [copied, setCopied] = useState(false);
  const callbackInput = useRef<HTMLInputElement>(null);

  useEffect(() => {
    let active = true;
    void api.getSSOConfig().then((config) => {
      if (!active) return;
      const baseURL = config.items.find(({ key }) => key === "PUBLIC_BASE_URL")?.effective_value ?? "";
      setSetup({ callback: config.user_portal_callback_url ?? "", portal: baseURL.replace(/\/$/, "") + "/ui" });
    }).catch((err: unknown) => {
      if (active) setError(readError(err));
    });
    return () => { active = false; };
  }, [api]);

  return <fieldset className="setting-group">
    <legend>Set up Microsoft Entra sign-in</legend>
    <ol>
      <li>In the Microsoft Entra admin center, open <strong>App registrations</strong> and create a single-tenant app. Under <strong>Authentication</strong>, add a <strong>Web</strong> redirect URI.</li>
      <li>Fill in the directory (tenant) ID and application (client) ID. Use <code>https://login.microsoftonline.com/&lt;tenant-id&gt;/v2.0</code> as the issuer. Create a client secret and set its value in the server environment. Enter the environment variable name in <strong>Client secret env</strong>.</li>
      <li>Under <strong>Token configuration</strong>, add a <strong>Security groups</strong> claim to the ID token using group Object IDs. Keep <code>groups</code> in <strong>Group claims</strong>. Save the provider and add an enabled mapping under <strong>Mappings</strong>.</li>
      <li>Open the {setup?.callback ? <a href={setup.portal} target="_blank" rel="noreferrer">User Portal</a> : "User Portal"} in a separate session. Sign in with a test employee and check the current team and role. Directory provisioning is optional for this setup.</li>
    </ol>
    {error && <p role="status">Could not load the callback URL. {error}</p>}
    {!setup && !error && <p role="status">Loading the callback URL…</p>}
    {setup && !setup.callback && <p>Set <strong>Public base URL</strong> in <strong>Settings → SSO runtime</strong> to see the redirect URI.</p>}
    {setup?.callback && <FieldRow label="User Portal callback URL" htmlFor="entra-callback-url">
      <Input id="entra-callback-url" ref={callbackInput} readOnly value={setup.callback} onFocus={(event) => event.currentTarget.select()} />
      <Button variant="outline" type="button" onClick={async () => setCopied(await writeClipboardText(setup.callback, callbackInput.current))}>
        {copied ? "Copied" : "Copy callback URL"}
      </Button>
    </FieldRow>}
  </fieldset>;
}

function OAuthConnectionsPanel({ api, teams }: { api: ControlApi; teams: Team[] }) {
  const confirm = useConfirmation();
  const [teamId, setTeamId] = useState("");
  const [offset, setOffset] = useState(0);
  const [reload, setReload] = useState(0);
  // The page keeps the offset that produced it, so the range label always
  // describes the rows on screen.
  const [page, setPage] = useState<(ControlOAuthGrantPage & { offset: number }) | null>(null);
  const [loading, setLoading] = useState(true);
  const [revoking, setRevoking] = useState(false);
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const requestId = useRef(0);

  const load = useCallback(async () => {
    const request = ++requestId.current;
    setLoading(true);
    try {
      const next = await api.listOAuthGrants({ team_id: teamId || undefined, limit: OAUTH_GRANT_PAGE_SIZE, offset });
      if (request !== requestId.current) return;
      if (next.grants.length === 0 && offset > 0) {
        // The page emptied, for example after a revocation: step back and keep
        // loading. The offset strictly decreases, so this always ends.
        setOffset(Math.min(offset - OAUTH_GRANT_PAGE_SIZE, lastOAuthGrantPageOffset(next.total)));
        return;
      }
      setPage({ ...next, offset });
      setLoading(false);
    } catch (err) {
      if (request !== requestId.current) return;
      setError(readError(err));
      setLoading(false);
    }
  }, [api, teamId, offset]);

  useEffect(() => {
    void load();
  }, [load, reload]);

  function clearNotices() {
    setError("");
    setMessage("");
  }

  async function revoke(grant: ControlOAuthGrant) {
    if (!await confirm({
      title: "Revoke OAuth connection?",
      description: `Revoke ${grant.client_name} for ${grant.team_name}? The client loses MCP access immediately and must be authorized again. This action is audited.`,
      confirmLabel: "Revoke",
      destructive: true,
    })) {
      return;
    }
    setRevoking(true);
    setError("");
    setMessage("");
    try {
      await api.revokeOAuthGrant(grant.id);
      requestId.current += 1;
      setPage(null);
      setLoading(true);
      setMessage(`Revoked ${grant.client_name} for ${grant.team_name}.`);
      setReload((value) => value + 1);
    } catch (err) {
      if (err instanceof ApiError && err.status === 404) {
        setError("This connection was already revoked or has expired.");
        setReload((value) => value + 1);
      } else {
        setError(readError(err));
      }
    } finally {
      setRevoking(false);
    }
  }

  const grants = page?.grants ?? [];
  const total = page?.total ?? 0;
  return (
    <section className="surface">
      <SectionHeading
        title="OAuth connections"
        actions={(
          <div className="button-row">
            {page !== null && <span className="form-meta">{total} active</span>}
            <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label="Refresh OAuth connections" disabled={loading} onClick={() => { clearNotices(); void load(); }}>
              <RefreshCw size={16} aria-hidden="true" />
            </Button>
          </div>
        )}
      />
      <p className="form-meta">MCP clients authorized through the built-in OAuth server. Revoking a connection stops its access tokens and refresh tokens.</p>
      <div className="inline-form">
        <FieldRow label="Team" htmlFor="oauth-grants-team">
          <NativeSelect id="oauth-grants-team" value={teamId} onChange={(event) => { clearNotices(); setTeamId(event.target.value); setOffset(0); }}>
            <NativeSelectOption value="">All teams</NativeSelectOption>
            {teams.map((team) => <NativeSelectOption value={team.id} key={team.id}>{team.name}</NativeSelectOption>)}
          </NativeSelect>
        </FieldRow>
      </div>
      {error && <div className="banner error" role="alert">{error}</div>}
      {message && <div className="banner neutral" role="status">{message}</div>}
      {page === null ? (
        loading ? <LoadingState label="Loading OAuth connections" compact /> : null
      ) : grants.length === 0 ? (
        <div className="table-placeholder">No active OAuth connections</div>
      ) : (
        <div className="table-wrap">
          <Table className="data-table">
            <TableHeader>
              <TableRow>
                <TableHead>Client</TableHead>
                <TableHead>Team</TableHead>
                <TableHead>Signed in as</TableHead>
                <TableHead>Resource</TableHead>
                <TableHead>Scopes</TableHead>
                <TableHead>Last used</TableHead>
                <TableHead>Expires</TableHead>
                <TableHead className="actions-cell">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {grants.map((grant) => (
                <TableRow key={grant.id}>
                  <TableCell>{grant.client_name}</TableCell>
                  <TableCell>{grant.team_name || shortId(grant.team_id)}</TableCell>
                  <TableCell>{grant.subject_display_name}<small className="table-subline">{grant.auth_source === "sso" ? "SSO" : "Team key"}</small></TableCell>
                  <TableCell><code>{grant.resource}</code></TableCell>
                  <TableCell>{grant.scopes.join(", ") || "none"}</TableCell>
                  <TableCell>{grant.last_used_at ? formatDate(grant.last_used_at) : "Never"}</TableCell>
                  <TableCell>{formatDate(grant.expires_at)}</TableCell>
                  <TableCell className="actions-cell">
                    <Button variant="ghost-destructive" size="icon" className="icon-button" type="button" aria-label={`Revoke ${grant.client_name} for ${grant.team_name || shortId(grant.team_id)}`} disabled={revoking || loading} onClick={() => void revoke(grant)}>
                      <Trash2 size={16} aria-hidden="true" />
                    </Button>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
      {page !== null && total > OAUTH_GRANT_PAGE_SIZE && (
        <div className="button-row">
          <span className="form-meta">{page.offset + 1}–{page.offset + grants.length} of {total}</span>
          <Button variant="outline" className="ghost-button" type="button" disabled={loading || offset === 0} onClick={() => { clearNotices(); setOffset(Math.max(0, offset - OAUTH_GRANT_PAGE_SIZE)); }}>Previous</Button>
          <Button variant="outline" className="ghost-button" type="button" disabled={loading || offset + OAUTH_GRANT_PAGE_SIZE >= total} onClick={() => { clearNotices(); setOffset(offset + OAUTH_GRANT_PAGE_SIZE); }}>Next</Button>
        </div>
      )}
    </section>
  );
}

function subjectBoundEndpoint(raw: string): boolean {
  if (!raw.includes("{subject}")) return false;
  try {
    const decoded = decodeURIComponent(raw);
    let marker = "SSOSUBJECT";
    while (raw.includes(marker) || decoded.includes(marker)) marker += "X";
    return ["{subject}", "{{subject}}"].some((placeholder) => {
      if (!raw.includes(placeholder)) return false;
      const url = new URL(raw.replaceAll(placeholder, marker));
      return decodeURIComponent(url.pathname).split("/").includes(marker) ||
        Array.from(url.searchParams.values()).includes(marker);
    });
  } catch (error) {
    if (error instanceof URIError || error instanceof TypeError) return false;
    throw error;
  }
}

function SSOProviderForm({
  draft,
  renewalSource,
  busy,
  onChange,
  onSubmit,
}: {
  draft: SSOProviderInput;
  renewalSource?: SSOProvider["renewal_source"];
  busy: boolean;
  onChange: (draft: SSOProviderInput) => void;
  onSubmit: (event: FormEvent<HTMLFormElement>) => void;
}) {
	const protectedResource = draft.protected_resource;
	const scopeMappingIDs = useRef<string[]>([]);
	const nextScopeMappingID = useRef(0);
	while (scopeMappingIDs.current.length < protectedResource.scope_mappings.length) {
		scopeMappingIDs.current.push(`oauth-scope-mapping-${nextScopeMappingID.current}`);
		nextScopeMappingID.current += 1;
	}
	if (scopeMappingIDs.current.length > protectedResource.scope_mappings.length) {
		scopeMappingIDs.current.length = protectedResource.scope_mappings.length;
	}
	const updateProtectedResource = (patch: Partial<SSOProviderInput["protected_resource"]>) => {
		onChange({ ...draft, protected_resource: { ...protectedResource, ...patch } });
	};
	const updateScopeMapping = (index: number, patch: Partial<SSOProviderInput["protected_resource"]["scope_mappings"][number]>) => {
		updateProtectedResource({
			scope_mappings: protectedResource.scope_mappings.map((mapping, current) => current === index ? { ...mapping, ...patch } : mapping),
		});
	};
	const addScopeMapping = () => {
		scopeMappingIDs.current.push(`oauth-scope-mapping-${nextScopeMappingID.current}`);
		nextScopeMappingID.current += 1;
		updateProtectedResource({ scope_mappings: [...protectedResource.scope_mappings, { external_scope: "", internal_scopes: ["read"] }] });
	};
	const removeScopeMapping = (index: number) => {
		scopeMappingIDs.current = scopeMappingIDs.current.filter((_, current) => current !== index);
		updateProtectedResource({ scope_mappings: protectedResource.scope_mappings.filter((_, current) => current !== index) });
	};

	return (
    <form className="edit-grid" onSubmit={onSubmit}>
      <fieldset className="setting-group"><legend>Connection and identity</legend>
      <FieldRow label="Name" htmlFor="sso-provider-name">
        <Input id="sso-provider-name" value={draft.name} onChange={(event) => onChange({ ...draft, name: event.target.value })} />
      </FieldRow>
      <FieldRow label="Kind" htmlFor="sso-provider-kind">
        <NativeSelect
          id="sso-provider-kind"
          value={draft.kind}
                  onChange={(event) => {
                    const kind = event.target.value as SSOProviderInput["kind"];
                    const previousDefault = draft.kind === "azure_ad" ? "oid" : "sub";
                    const nextDefault = kind === "azure_ad" ? "oid" : "sub";
                    onChange({ ...draft, kind, entitlement_lookup: kind === "generic_oidc" ? draft.entitlement_lookup : null, identity_claim: draft.identity_claim === previousDefault ? nextDefault : draft.identity_claim });
                  }}
        >
          <NativeSelectOption value="azure_ad">Azure AD</NativeSelectOption>
          <NativeSelectOption value="pingone">PingOne</NativeSelectOption>
          <NativeSelectOption value="generic_oidc">OIDC</NativeSelectOption>
        </NativeSelect>
      </FieldRow>
      <FieldRow label="Issuer URL" htmlFor="sso-issuer-url">
        <Input id="sso-issuer-url" value={draft.issuer_url} onChange={(event) => onChange({ ...draft, issuer_url: event.target.value })} />
      </FieldRow>
      <FieldRow label="Tenant ID" htmlFor="sso-tenant-id">
        <Input id="sso-tenant-id" value={draft.tenant_id} onChange={(event) => onChange({ ...draft, tenant_id: event.target.value })} placeholder="Azure Entra tenant GUID" />
      </FieldRow>
      <FieldRow label="Stable identity claim" htmlFor="sso-identity-claim">
        <Input id="sso-identity-claim" value={draft.identity_claim} onChange={(event) => onChange({ ...draft, identity_claim: event.target.value })} placeholder={draft.kind === "azure_ad" ? "oid" : "sub"} />
      </FieldRow>
      <FieldRow label="Client ID" htmlFor="sso-client-id">
        <Input id="sso-client-id" value={draft.client_id} onChange={(event) => onChange({ ...draft, client_id: event.target.value })} />
      </FieldRow>
      <FieldRow label="Client secret env" htmlFor="sso-client-secret-env">
        <Input id="sso-client-secret-env" value={draft.client_secret_env} onChange={(event) => onChange({ ...draft, client_secret_env: event.target.value })} />
      </FieldRow>
      </fieldset>
      <fieldset className="setting-group"><legend>Claims and groups</legend>
      <FieldRow label="Scopes" htmlFor="sso-scopes">
        <ListInput id="sso-scopes" value={draft.scopes} onChange={(scopes) => onChange({ ...draft, scopes })} />
      </FieldRow>
      <FieldRow label="Group claims" htmlFor="sso-group-claims">
        <ListInput id="sso-group-claims" value={draft.group_claims} onChange={(group_claims) => onChange({ ...draft, group_claims })} />
      </FieldRow>
      <FieldRow label="Groups endpoint" htmlFor="sso-groups-endpoint">
        <Input id="sso-groups-endpoint" value={draft.groups_endpoint} onChange={(event) => onChange({ ...draft, groups_endpoint: event.target.value })} />
      </FieldRow>
		<FieldRow label="Groups scopes" htmlFor="sso-groups-scopes">
    <ListInput id="sso-groups-scopes" value={draft.groups_scopes} onChange={(groups_scopes) => onChange({ ...draft, groups_scopes })} />
  </FieldRow>
      <p aria-label="Effective membership source">{renewalSource === "directory" ? "Current SCIM directory membership" : draft.entitlement_lookup?.mode === "zitadel_project_roles" ? "Current ZITADEL project roles" : subjectBoundEndpoint(draft.groups_endpoint) && draft.client_secret_env.trim() && draft.groups_scopes.length ? "Background group verification configured" : "Interactive sign-in evidence"}. Renewal is automatic when current membership can be verified. An active SCIM directory takes precedence. Background lookup requires available server credentials. Changing membership authority requires reconnecting affected clients.</p>
      {draft.kind === "generic_oidc" && <>
        <FieldRow label="Membership source" htmlFor="sso-membership-source">
          <NativeSelect id="sso-membership-source" value={draft.entitlement_lookup?.mode ?? ""} onChange={(event) => onChange({ ...draft, entitlement_lookup: { mode: event.target.value as "" | "zitadel_project_roles", project_id: "", organization_id: "", credential_alias: "" }, groups_endpoint: "", groups_scopes: [] })}>
            <NativeSelectOption value="">Configured claims or groups</NativeSelectOption>
            <NativeSelectOption value="zitadel_project_roles">ZITADEL project roles</NativeSelectOption>
          </NativeSelect>
        </FieldRow>
        {draft.entitlement_lookup?.mode === "zitadel_project_roles" && <>
          <FieldRow label="ZITADEL project ID" htmlFor="sso-project-id"><Input id="sso-project-id" value={draft.entitlement_lookup.project_id} onChange={(event) => onChange({ ...draft, entitlement_lookup: { ...draft.entitlement_lookup!, project_id: event.target.value } })} /></FieldRow>
          <FieldRow label="ZITADEL organization ID" htmlFor="sso-organization-id"><Input id="sso-organization-id" value={draft.entitlement_lookup.organization_id} onChange={(event) => onChange({ ...draft, entitlement_lookup: { ...draft.entitlement_lookup!, organization_id: event.target.value } })} /></FieldRow>
          <FieldRow label="Service credential alias" htmlFor="sso-service-alias"><Input id="sso-service-alias" value={draft.entitlement_lookup.credential_alias} onChange={(event) => onChange({ ...draft, entitlement_lookup: { ...draft.entitlement_lookup!, credential_alias: event.target.value } })} /></FieldRow>
          <p>Renewal uses current project roles automatically. Configure a read-only service account on the server. Changing this source requires reconnecting existing clients.</p>
        </>}
      </>}
		</fieldset>
		<fieldset className="oauth-provider-config setting-group">
			<legend>MCP access tokens</legend>
			<Label className="toggle-row span" htmlFor="sso-oauth-enabled">
				<span>Accept OAuth JWTs on MCP</span>
				<Switch id="sso-oauth-enabled" checked={protectedResource.enabled} onCheckedChange={(event) => updateProtectedResource({ enabled: (event === true) })} />
			</Label>
			<FieldRow label="Allowed audiences" htmlFor="sso-oauth-audiences">
     <ListInput id="sso-oauth-audiences" value={protectedResource.audiences} onChange={(audiences) => updateProtectedResource({ audiences })} placeholder="api://dense-mem" />
   </FieldRow>
			<FieldRow label="JWKS source" htmlFor="sso-oauth-jwks-source">
     <NativeSelect id="sso-oauth-jwks-source" value={protectedResource.jwks_source} onChange={(event) => updateProtectedResource({ jwks_source: event.target.value as "discovery" | "static", jwks_uri: event.target.value === "discovery" ? "" : protectedResource.jwks_uri })}>
            <NativeSelectOption value="discovery">OIDC discovery</NativeSelectOption>
            <NativeSelectOption value="static">Static JWKS URL</NativeSelectOption>
          </NativeSelect>
   </FieldRow>
			<FieldRow label="JWKS URL" htmlFor="sso-oauth-jwks-uri">
     <Input id="sso-oauth-jwks-uri" value={protectedResource.jwks_uri} disabled={protectedResource.jwks_source === "discovery"} onChange={(event) => updateProtectedResource({ jwks_uri: event.target.value })} placeholder="https://idp.example.com/.well-known/jwks.json" />
   </FieldRow>
			<FieldRow label="Signature algorithms" htmlFor="sso-oauth-algorithms">
     <ListInput id="sso-oauth-algorithms" value={protectedResource.algorithms} onChange={(algorithms) => updateProtectedResource({ algorithms })} />
   </FieldRow>
			<FieldRow label="Scope claim" htmlFor="sso-oauth-scope-claim">
     <Input id="sso-oauth-scope-claim" value={protectedResource.scope_claim} onChange={(event) => updateProtectedResource({ scope_claim: event.target.value })} placeholder="scope or scp" />
   </FieldRow>
			<FieldRow label="Team claim" htmlFor="sso-oauth-team-claim">
     <Input id="sso-oauth-team-claim" value={protectedResource.team_claim} onChange={(event) => updateProtectedResource({ team_claim: event.target.value })} placeholder="Optional UUID claim" />
   </FieldRow>
			<div className="oauth-mapping-heading span">
				<strong>Scope mappings</strong>
				<Button variant="outline" className="ghost-button compact" type="button" onClick={addScopeMapping}>
					<Plus size={15} aria-hidden="true" />
					Add mapping
				</Button>
			</div>
			{protectedResource.scope_mappings.map((mapping, index) => {
				const mappingID = scopeMappingIDs.current[index];
				return (
					<div className="oauth-scope-mapping span" key={mappingID}>
						<FieldRow label="External scope" htmlFor={`${mappingID}-external-scope`}>
        <Input id={`${mappingID}-external-scope`} value={mapping.external_scope} onChange={(event) => updateScopeMapping(index, { external_scope: event.target.value })} />
      </FieldRow>
						<div className="permission-checkbox-group" aria-label={`Internal scopes for ${mapping.external_scope || `mapping ${index + 1}`}`}>
							{(["read", "write", "feedback:read"] as const).map((scope) => (
								<Label className="permission-checkbox" key={scope}>
									<Checkbox
										checked={mapping.internal_scopes.includes(scope)}
										onCheckedChange={(event) => updateScopeMapping(index, { internal_scopes: (event === true) ? [...mapping.internal_scopes, scope] : mapping.internal_scopes.filter((value) => value !== scope) })}
									/>
									{scope}
								</Label>
							))}
						</div>
						<Button variant="ghost-destructive" size="icon" className="icon-button" type="button" aria-label={`Remove OAuth scope mapping ${index + 1}`} onClick={() => removeScopeMapping(index)}>
							<Trash2 size={15} aria-hidden="true" />
						</Button>
					</div>
				);
			})}
		</fieldset>
		<FieldRow label="Enabled" htmlFor="sso-enabled">
    <Label className="checkbox-row" htmlFor="sso-enabled">
          <Checkbox id="sso-enabled" checked={draft.enabled} onCheckedChange={(event) => onChange({ ...draft, enabled: (event === true) })} />
          <span>{draft.enabled ? "enabled" : "disabled"}</span>
        </Label>
  </FieldRow>
      <div className="button-row span">
        <Button variant="default" className="primary-button" type="submit" disabled={busy}>
          <Check size={16} aria-hidden="true" />
          Save provider
        </Button>
      </div>
    </form>
  );
}

function SSOMappingForm({
  teams,
  draft,
  busy,
  onChange,
  onSubmit,
}: {
  teams: Team[];
  draft: SSOGroupMappingInput;
  busy: boolean;
  onChange: (draft: SSOGroupMappingInput) => void;
  onSubmit: (event: FormEvent<HTMLFormElement>) => void;
}) {
  function updateRole(role: MembershipRole) {
    onChange({ ...draft, role, scopes: role === "manager" ? ["read", "write", ...(draft.scopes.includes("feedback:read") ? ["feedback:read"] : [])] : draft.scopes });
  }
  const feedbackAccess = draft.scopes.includes("feedback:read");

  return (
    <form className="inline-form sso-mapping-form" onSubmit={onSubmit}>
      <FieldRow label="Team" htmlFor="sso-map-team">
        <NativeSelect id="sso-map-team" value={draft.team_id} onChange={(event) => onChange({ ...draft, team_id: event.target.value })}>
          {teams.map((team) => <NativeSelectOption value={team.id} key={team.id}>{team.name}</NativeSelectOption>)}
        </NativeSelect>
      </FieldRow>
      <FieldRow label="Group ID" htmlFor="sso-map-group-id">
        <Input id="sso-map-group-id" value={draft.group_id} onChange={(event) => onChange({ ...draft, group_id: event.target.value })} />
      </FieldRow>
      <FieldRow label="Role" htmlFor="sso-map-role">
        <NativeSelect id="sso-map-role" value={draft.role} onChange={(event) => updateRole(event.target.value as MembershipRole)}>
          <NativeSelectOption value="member">Member</NativeSelectOption>
          <NativeSelectOption value="manager">Manager</NativeSelectOption>
        </NativeSelect>
      </FieldRow>
      {draft.role === "member" && (
        <>
          <FieldRow label="Permission" htmlFor="sso-map-permission">
            <NativeSelect
              id="sso-map-permission"
              value={draft.scopes.includes("write") ? "read_write" : "read"}
              onChange={(event) => onChange({ ...draft, scopes: [...(event.target.value === "read_write" ? ["read", "write"] : ["read"]), ...(feedbackAccess ? ["feedback:read"] : [])] })}
            >
              <NativeSelectOption value="read">Read</NativeSelectOption>
              <NativeSelectOption value="read_write">Read/write</NativeSelectOption>
            </NativeSelect>
          </FieldRow>
        </>
      )}
      <Label className="toggle-row span" htmlFor="sso-map-feedback-access">
        <Switch id="sso-map-feedback-access" checked={feedbackAccess} onCheckedChange={(event) => onChange({ ...draft, scopes: (event === true) ? [...draft.scopes, "feedback:read"] : draft.scopes.filter((scope) => scope !== "feedback:read") })} />
        <span>Recall feedback access</span>
      </Label>
      <Label className="toggle-row span" htmlFor="sso-map-enabled">
        <span>Enabled</span>
        <Switch id="sso-map-enabled" checked={draft.enabled} onCheckedChange={(event) => onChange({ ...draft, enabled: (event === true) })} />
      </Label>
      <Button variant="default" className="primary-button compact" type="submit" disabled={busy || teams.length === 0}>
        <Plus size={16} aria-hidden="true" />
        Add
      </Button>
    </form>
  );
}

function SSOMappingTable({ mappings, onDelete }: { mappings: SSOGroupMapping[]; onDelete: (mappingId: string) => void }) {
  if (mappings.length === 0) {
    return <div className="table-placeholder">No group mappings</div>;
  }
  return (
    <div className="table-wrap">
      <Table className="data-table">
        <TableHeader>
          <TableRow>
            <TableHead>Team</TableHead>
            <TableHead>Group</TableHead>
            <TableHead>Permission</TableHead>
            <TableHead>Role</TableHead>
            <TableHead>Status</TableHead>
            <TableHead className="actions-cell">Actions</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {mappings.map((mapping) => (
            <TableRow key={mapping.id}>
              <TableCell>{mapping.team_name || shortId(mapping.team_id)}</TableCell>
              <TableCell><code>{mapping.group_id}</code></TableCell>
              <TableCell>{membershipGrantLabel(mapping.scopes)}</TableCell>
              <TableCell>{membershipRoleLabel(mapping.role)}</TableCell>
              <TableCell><span className={mapping.enabled ? "status-pill neutral" : "status-pill warning"}>{mapping.enabled ? "enabled" : "disabled"}</span></TableCell>
              <TableCell className="actions-cell">
                <Button variant="ghost-destructive" size="icon" className="icon-button" type="button" aria-label="Delete group mapping" onClick={() => onDelete(mapping.id)}>
                  <Trash2 size={16} aria-hidden="true" />
                </Button>
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  );
}

function emptyProviderInput(): SSOProviderInput {
  return {
    name: "",
    kind: "azure_ad",
    issuer_url: "",
    tenant_id: "",
    identity_claim: "oid",
    client_id: "",
    client_secret_env: "",
    scopes: ["openid", "profile", "email"],
    group_claims: ["groups"],
		groups_endpoint: "",
		groups_scopes: [],
		protected_resource: {
			enabled: false,
			audiences: [],
			jwks_source: "discovery",
			jwks_uri: "",
			algorithms: ["RS256"],
			scope_claim: "scope",
			scope_mappings: [],
			team_claim: "",
		},
		enabled: true,
  };
}

function providerToInput(provider: SSOProvider): SSOProviderInput {
  return {
    name: provider.name,
    kind: provider.kind,
    issuer_url: provider.issuer_url,
    tenant_id: provider.tenant_id,
    identity_claim: provider.identity_claim,
    client_id: provider.client_id,
    client_secret_env: provider.client_secret_env,
    scopes: provider.scopes,
    group_claims: provider.group_claims,
		entitlement_lookup: provider.entitlement_lookup,
 groups_endpoint: provider.groups_endpoint,
		groups_scopes: provider.groups_scopes,
		protected_resource: provider.protected_resource,
		enabled: provider.enabled,
  };
}

function emptyMappingInput(teamId: string): SSOGroupMappingInput {
  return {
    team_id: teamId,
    group_id: "",
    scopes: ["read"],
    role: "member",
    enabled: true,
  };
}

// ListInput keeps the typed text, including a trailing comma, for display while
// the parent receives the parsed list on every change. It shows the parent's
// list again whenever that list no longer matches the typed text.
function ListInput({ id, value, onChange, placeholder }: { id: string; value: string[]; onChange: (next: string[]) => void; placeholder?: string }) {
  const [text, setText] = useState(() => value.join(", "));
  const display = sameList(splitList(text), value) ? text : value.join(", ");
  return <Input id={id} value={display} placeholder={placeholder} onChange={(event) => { setText(event.target.value); onChange(splitList(event.target.value)); }} />;
}

function sameList(left: string[], right: string[]): boolean {
  return left.length === right.length && left.every((item, index) => item === right[index]);
}

function splitList(value: string): string[] {
  return value.split(",").map((item) => item.trim()).filter(Boolean);
}
