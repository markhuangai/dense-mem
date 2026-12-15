import { useConfirmation } from "../ui/confirmation";
import { useUnsavedChanges } from "../ui/navigation";
import { Label } from "../ui/primitives/label";
import { Input } from "../ui/primitives/input";
import type { DirectoryRoleEntitlement } from "../api";
import { Button } from "../ui/primitives/button";
import { Table, TableHeader, TableRow, TableHead, TableBody, TableCell } from "../ui/primitives/table";
import { FormEvent, useEffect, useRef, useState } from "react";
import { Check, Eye, KeyRound, Play, Power, RefreshCw, Trash2 } from "lucide-react";
import {
  ApiError,
  ControlAdminGroup,
  ControlApi,
  DirectoryConnector,
  DirectoryConnectorInput,
  DirectoryCredential,
  DirectoryPreview,
  SSOProvider,
  Team,
} from "../api";
import { FieldRow, SecretBox, SectionHeading } from "../ui/components";
import { readError } from "./utils";

const defaultGroupPattern = "^gAD7485(?P<team>.+?)(?P<role>Readonly|Member|Manager)Permission$";
const defaultRoleEntitlements: Record<string, DirectoryRoleEntitlement> = {
  Readonly: { role: "member", scopes: ["read"] },
  Member: { role: "member", scopes: ["read", "write"] },
  Manager: { role: "manager", scopes: ["read", "write", "feedback:read"] },
};

type ConnectorDraft = {
  group_pattern: string;
  role_entitlements: (DirectoryRoleEntitlement & { capture: string })[];
  max_auto_teams: string;
};

export function DirectoryAutomationPanel({ api, provider, teams }: { api: ControlApi; provider: SSOProvider; teams: Team[] }) {
  const confirm = useConfirmation();
  const [connector, setConnector] = useState<DirectoryConnector | null>(null);
  const [draft, setDraft] = useState<ConnectorDraft>(() => emptyConnectorDraft());
  const [preview, setPreview] = useState<DirectoryPreview | null>(null);
  const [credential, setCredential] = useState<DirectoryCredential | null>(null);
  const [adminGroups, setAdminGroups] = useState<ControlAdminGroup[]>([]);
  const [adminGroupID, setAdminGroupID] = useState("");
  const [adminGroupName, setAdminGroupName] = useState("");
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const [loading, setLoading] = useState(false);
  const requestID = useRef(0);
  useUnsavedChanges(JSON.stringify(draft) !== JSON.stringify(connector ? connectorToDraft(connector) : emptyConnectorDraft()) || Boolean(adminGroupID || adminGroupName));

  useEffect(() => {
    const activeRequest = requestID.current + 1;
    requestID.current = activeRequest;
    setLoading(true);
    setError("");
    setMessage("");
    setPreview(null);
    setCredential(null);

    async function load() {
      try {
        const [nextConnector, nextAdminGroups] = await Promise.all([
          loadConnector(api, provider.id),
          api.listControlAdminGroups(provider.id),
        ]);
        if (requestID.current !== activeRequest) {
          return;
        }
        setConnector(nextConnector);
        setDraft(nextConnector ? connectorToDraft(nextConnector) : emptyConnectorDraft());
        setAdminGroups(nextAdminGroups);
      } catch (loadError) {
        if (requestID.current === activeRequest) {
          setError(readError(loadError));
        }
      } finally {
        if (requestID.current === activeRequest) {
          setLoading(false);
        }
      }
    }

    void load();
  }, [api, provider.id]);

  async function saveConnector(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    let input: DirectoryConnectorInput;
    try {
      input = connectorInputFromDraft(draft);
    } catch (parseError) {
      setError(readError(parseError));
      return;
    }
    setLoading(true);
    setError("");
    setMessage("");
    try {
      if (connector) {
        const saved = await api.updateDirectoryConnector(connector.id, input);
        setConnector(saved);
        setDraft(connectorToDraft(saved));
        setPreview(null);
        setMessage("Directory policy saved.");
      } else {
        const created = await api.createDirectoryConnector(provider.id, input);
        setConnector(created.connector);
        setDraft(connectorToDraft(created.connector));
        setCredential(created.credential);
        setMessage("Connector created disabled. Copy one credential method before dismissing it.");
      }
    } catch (saveError) {
      setError(readError(saveError));
    } finally {
      setLoading(false);
    }
  }

  async function refreshPreview() {
    if (!connector) {
      return;
    }
    setLoading(true);
    setError("");
    setMessage("");
    try {
      const nextPreview = await api.previewDirectoryConnector(connector.id);
      setPreview(nextPreview);
      setMessage("Preview refreshed. Activation requires this exact preview version.");
    } catch (previewError) {
      setError(readError(previewError));
    } finally {
      setLoading(false);
    }
  }

  async function setStatus(status: DirectoryConnector["status"]) {
    if (!connector) {
      return;
    }
    if (status === "active" && !preview) {
      setError("Refresh the directory preview before activating the connector.");
      return;
    }
	    if (status === "disabled" && !await confirm({ title: "Disable directory automation?", description: "Disable directory automation? Existing directory-created teams remain, while directory grants are revoked until a later activation.", confirmLabel: "Disable directory automation", destructive: true })) {
      return;
    }
    setLoading(true);
    setError("");
    setMessage("");
    try {
      const updated = await api.setDirectoryConnectorStatus(connector.id, status, status === "active" ? preview?.version : "");
      setConnector(updated);
      setDraft(connectorToDraft(updated));
      setMessage(status === "active" ? "Directory automation is active." : status === "observe" ? "Directory automation is observing SCIM changes." : "Directory automation is disabled.");
    } catch (statusError) {
      setError(readError(statusError));
    } finally {
      setLoading(false);
    }
  }

  async function rotateCredentials() {
    if (!connector || !await confirm({ title: "Rotate credentials?", description: "Rotate the directory credentials? Existing bearer and OAuth credentials stop working immediately.", confirmLabel: "Rotate credentials", destructive: true })) {
      return;
    }
    setLoading(true);
    setError("");
    setMessage("");
    try {
      setCredential(await api.rotateDirectoryCredentials(connector.id));
      setMessage("Directory credentials rotated. Copy a replacement before dismissing it.");
    } catch (rotateError) {
      setError(readError(rotateError));
    } finally {
      setLoading(false);
    }
  }

  async function addAdminGroup(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
	    const groupID = adminGroupID.trim();
	    if (!groupID) {
      setError("Control admin group ID is required.");
      return;
    }
    setLoading(true);
    setError("");
    setMessage("");
    try {
      const created = await api.createControlAdminGroup(provider.id, {
	        group_id: groupID,
	        group_name: adminGroupName.trim(),
        enabled: true,
      });
      setAdminGroups((current) => [...current, created]);
      setAdminGroupID("");
      setAdminGroupName("");
      setMessage("Control-admin group added.");
    } catch (createError) {
      setError(readError(createError));
    } finally {
      setLoading(false);
    }
  }

  async function retireAdminGroup(group: ControlAdminGroup) {
    if (!await confirm({ title: "Remove control access?", description: `Remove ${group.group_name || group.group_id} from control access?`, confirmLabel: "Remove control access", destructive: true })) {
      return;
    }
    setLoading(true);
    setError("");
    setMessage("");
    try {
      await api.deleteControlAdminGroup(provider.id, group.id);
      setAdminGroups((current) => current.filter((item) => item.id !== group.id));
      setMessage("Control-admin group removed.");
    } catch (deleteError) {
      setError(readError(deleteError));
    } finally {
      setLoading(false);
    }
  }

  async function adoptCandidate(candidate: DirectoryPreview["candidates"][number]) {
    if (!connector) {
      return;
    }
	    const team = teams.find((item) => item.id === candidate.team_id);
    if (!team) {
      setError("The directory-created team is not available in this control session.");
      return;
    }
    if (!await confirm({ title: "Adopt team?", description: `Adopt ${team.name}? It remains available but future directory removal will not archive it.`, confirmLabel: "Adopt team", destructive: true })) {
      return;
    }
    setLoading(true);
    setError("");
    setMessage("");
    try {
      await api.adoptDirectoryGroupTeam(connector.id, candidate.group_id, team.id);
      setMessage(`${team.name} is now an adopted team.`);
      await refreshPreview();
    } catch (adoptError) {
      setError(readError(adoptError));
      setLoading(false);
    }
  }

  return (
    <>
      <section className="surface">
        <SectionHeading
          title="Directory automation"
          subtitle="One connector per provider. SCIM observes first, then makes teams and memberships authoritative after activation."
          actions={connector ? <span className={`status-pill ${connector.status === "active" ? "neutral" : "warning"}`}>{connector.status}</span> : undefined}
        />
        {error && <div className="banner error" role="alert">{error}</div>}
        {message && <div className="banner neutral">{message}</div>}
        <form className="edit-grid" onSubmit={saveConnector}>
          <FieldRow label="Group pattern" htmlFor="directory-group-pattern">
            <Input id="directory-group-pattern" value={draft.group_pattern} onChange={(event) => setDraft((current) => ({ ...current, group_pattern: event.target.value }))} spellCheck={false} />
          </FieldRow>
          <fieldset className="typed-rows span">
            <legend>Role entitlements</legend>
            {draft.role_entitlements.map((row, index) => {
              const update = (patch: Partial<typeof row>) => setDraft((current) => ({
                ...current, role_entitlements: current.role_entitlements.map((item, i) => i === index ? { ...item, ...patch } : item),
              }));
              return <fieldset key={index}>
                <legend>Mapping {index + 1}</legend>
                <label>Role capture<Input value={row.capture} onChange={(event) => update({ capture: event.target.value })} /></label>
                <label>Membership<select value={row.role} onChange={(event) => update({ role: event.target.value === "manager" ? "manager" : "member" })}>
                  <option value="member">Member</option><option value="manager">Manager</option>
                </select></label>
                {["read", "write", "feedback:read"].map((scope) => <label key={scope}>
                  <input type="checkbox" checked={row.scopes.includes(scope)} onChange={(event) => update({ scopes: event.target.checked ? [...row.scopes, scope] : row.scopes.filter((item) => item !== scope) })} /> {scope}
                </label>)}
                <Button type="button" variant="outline" onClick={() => setDraft({ ...draft, role_entitlements: draft.role_entitlements.filter((_, i) => i !== index) })}>Remove mapping</Button>
              </fieldset>;
            })}
            <Button type="button" variant="outline" onClick={() => setDraft({ ...draft, role_entitlements: [...draft.role_entitlements, { capture: "", role: "member", scopes: ["read"] }] })}>Add mapping</Button>
          </fieldset>
          <FieldRow label="Maximum auto-created teams" htmlFor="directory-max-auto-teams">
            <Input id="directory-max-auto-teams" type="number" min="1" max="1000" value={draft.max_auto_teams} onChange={(event) => setDraft((current) => ({ ...current, max_auto_teams: event.target.value }))} />
          </FieldRow>
          <div className="button-row span">
            <Button variant="default" className="primary-button" type="submit" disabled={loading}>
              <Check size={16} aria-hidden="true" />
              {connector ? "Save directory policy" : "Create connector"}
            </Button>
            {connector && (
              <>
                <Button variant="outline" className="ghost-button" type="button" disabled={loading || connector.status === "disabled"} onClick={() => void refreshPreview()}>
                  <Eye size={16} aria-hidden="true" />
                  Preview
                </Button>
                {connector.status === "disabled" && (
                  <Button variant="outline" className="ghost-button" type="button" disabled={loading} onClick={() => void setStatus("observe")}>
                    <Play size={16} aria-hidden="true" />
                    Start observe
                  </Button>
                )}
                {connector.status === "observe" && (
                  <Button variant="default" className="primary-button" type="button" disabled={loading || !preview} onClick={() => void setStatus("active")}>
                    <Power size={16} aria-hidden="true" />
                    Activate preview
                  </Button>
                )}
                {connector.status !== "disabled" && (
                  <Button variant="destructive" className="danger-button" type="button" disabled={loading} onClick={() => void setStatus("disabled")}>
                    <Power size={16} aria-hidden="true" />
                    Disable
                  </Button>
                )}
                <Button variant="outline" className="ghost-button" type="button" disabled={loading} onClick={() => void rotateCredentials()}>
                  <KeyRound size={16} aria-hidden="true" />
                  Rotate credentials
                </Button>
              </>
            )}
          </div>
        </form>
        {connector && (
          <div className="banner neutral">
            SCIM base path: <code>{connector.scim_path}</code>. Set the HTTPS SCIM ingress URL in Config before provisioning from Entra.
          </div>
        )}
        {credential && <DirectoryCredentialNotice credential={credential} onDismiss={() => setCredential(null)} />}
      </section>

      {preview && connector && (
        <section className="surface">
          <SectionHeading title="Directory preview" subtitle={`Version ${preview.version}`} actions={<Button variant="ghost" size="icon" className="icon-button" type="button" aria-label="Refresh directory preview" onClick={() => void refreshPreview()}><RefreshCw size={16} aria-hidden="true" /></Button>} />
          <DirectoryPreviewTable candidates={preview.candidates} teams={teams} onAdopt={(candidate) => void adoptCandidate(candidate)} />
          {preview.issues.length > 0 && (
            <div className="table-wrap">
              <Table className="data-table">
                <TableHeader><TableRow><TableHead>Issue</TableHead><TableHead>Detail</TableHead><TableHead>Status</TableHead></TableRow></TableHeader>
                <TableBody>{preview.issues.map((issue) => <TableRow key={`${issue.kind}-${issue.detail}`}><TableCell>{issue.kind}</TableCell><TableCell>{issue.detail}</TableCell><TableCell>{issue.active ? "active" : "resolved"}</TableCell></TableRow>)}</TableBody>
              </Table>
            </div>
          )}
        </section>
      )}

      <section className="surface">
        <SectionHeading title="Control SSO administrators" subtitle="Members of any enabled group can use this provider to enter the control portal; the break-glass token remains available." meta={adminGroups.length} />
        <form className="inline-form" onSubmit={addAdminGroup}>
          <FieldRow label="Entra group ID" htmlFor="control-admin-group-id">
            <Input id="control-admin-group-id" value={adminGroupID} onChange={(event) => setAdminGroupID(event.target.value)} />
          </FieldRow>
          <FieldRow label="Display name" htmlFor="control-admin-group-name">
            <Input id="control-admin-group-name" value={adminGroupName} onChange={(event) => setAdminGroupName(event.target.value)} />
          </FieldRow>
          <div className="button-row">
            <Button variant="default" className="primary-button compact" type="submit" disabled={loading}>
              <Check size={16} aria-hidden="true" />
              Add control admin group
            </Button>
          </div>
        </form>
        {adminGroups.length === 0 ? (
          <div className="table-placeholder">No control-admin groups configured</div>
        ) : (
          <div className="table-wrap">
            <Table className="data-table">
              <TableHeader><TableRow><TableHead>Name</TableHead><TableHead>Group ID</TableHead><TableHead>Status</TableHead><TableHead className="actions-cell">Actions</TableHead></TableRow></TableHeader>
              <TableBody>{adminGroups.map((group) => (
                <TableRow key={group.id}>
                  <TableCell>{group.group_name || "Unnamed group"}</TableCell>
                  <TableCell><code>{group.group_id}</code></TableCell>
                  <TableCell><span className={group.enabled ? "status-pill neutral" : "status-pill warning"}>{group.enabled ? "enabled" : "disabled"}</span></TableCell>
                  <TableCell className="actions-cell"><Button variant="ghost-destructive" size="icon" className="icon-button" type="button" aria-label={`Remove ${group.group_name || group.group_id} from control access`} disabled={loading} onClick={() => void retireAdminGroup(group)}><Trash2 size={16} aria-hidden="true" /></Button></TableCell>
                </TableRow>
              ))}</TableBody>
            </Table>
          </div>
        )}
      </section>
    </>
  );
}

function emptyConnectorDraft(): ConnectorDraft {
  return {
    group_pattern: defaultGroupPattern,
    role_entitlements: Object.entries(defaultRoleEntitlements).map(([capture, value]) => ({ capture, ...value })),
    max_auto_teams: "100",
  };
}

function connectorToDraft(connector: DirectoryConnector): ConnectorDraft {
  return {
    group_pattern: connector.group_pattern,
    role_entitlements: Object.entries(connector.role_entitlements).map(([capture, value]) => ({ capture, ...value })),
    max_auto_teams: String(connector.max_auto_teams),
  };
}

function connectorInputFromDraft(draft: ConnectorDraft): DirectoryConnectorInput {
  const maxAutoTeams = Number(draft.max_auto_teams);
  if (!Number.isInteger(maxAutoTeams) || maxAutoTeams < 1 || maxAutoTeams > 1000) {
    throw new Error("Maximum auto-created teams must be an integer between 1 and 1000.");
  }
  const keys = new Set<string>();
  if (!draft.role_entitlements.length) throw new Error("Add at least one role mapping.");
  for (const row of draft.role_entitlements) {
    const key = row.capture.trim();
    if (!key || !row.scopes.length) throw new Error("Each role needs a capture and at least one scope.");
    if (keys.has(key)) throw new Error(`Duplicate role capture: ${key}`);
    if (/^manager$/i.test(key) && row.role !== "manager") throw new Error("Manager must map to manager.");
    if (/^read(only)?$/i.test(key.replaceAll("-", "")) && (row.role === "manager" || row.scopes.includes("write"))) {
      throw new Error("Read-only roles cannot grant write.");
    }
    keys.add(key);
  }
  const roleEntitlements = Object.fromEntries(draft.role_entitlements.map(({ capture, role, scopes }) => [capture.trim(), { role, scopes }]));
  return {
    group_pattern: draft.group_pattern,
    role_entitlements: roleEntitlements,
    max_auto_teams: maxAutoTeams,
  };
}

async function loadConnector(api: ControlApi, providerID: string): Promise<DirectoryConnector | null> {
  try {
    return await api.getDirectoryConnector(providerID);
  } catch (error) {
    if (error instanceof ApiError && error.status === 404) {
      return null;
    }
    throw error;
  }
}

function DirectoryCredentialNotice({ credential, onDismiss }: { credential: DirectoryCredential; onDismiss: () => void }) {
  return (
    <div className="banner warning">
      <p>Copy one authentication method now. Dense-Mem stores only hashes and will not show these values again.</p>
      <Label>Bearer token</Label>
      <SecretBox value={credential.bearer_token} valueLabel="Directory bearer token" copyLabel="Copy directory bearer token" dismissLabel="Dismiss directory credentials" onDismiss={onDismiss} />
      <Label>OAuth client ID</Label>
      <SecretBox value={credential.oauth_client_id} valueLabel="Directory OAuth client ID" copyLabel="Copy directory OAuth client ID" dismissLabel="Dismiss directory credentials" onDismiss={onDismiss} />
      <Label>OAuth client secret</Label>
      <SecretBox value={credential.oauth_client_secret} valueLabel="Directory OAuth client secret" copyLabel="Copy directory OAuth client secret" dismissLabel="Dismiss directory credentials" onDismiss={onDismiss} />
    </div>
  );
}

function DirectoryPreviewTable({ candidates, teams, onAdopt }: { candidates: DirectoryPreview["candidates"]; teams: Team[]; onAdopt: (candidate: DirectoryPreview["candidates"][number]) => void }) {
  if (candidates.length === 0) {
    return <div className="table-placeholder">No groups match the directory policy</div>;
  }
  return (
    <div className="table-wrap">
      <Table className="data-table">
        <TableHeader><TableRow><TableHead>Group</TableHead><TableHead>Team</TableHead><TableHead>Access</TableHead><TableHead>Binding</TableHead><TableHead className="actions-cell">Actions</TableHead></TableRow></TableHeader>
        <TableBody>{candidates.map((candidate) => {
          // Gate on the same team ID the adopt action uses; names are not unique.
          const canAdopt = candidate.binding_origin === "directory_created" && teams.some((item) => item.id === candidate.team_id);
          return (
            <TableRow key={candidate.group_id}>
              <TableCell>{candidate.display_name}</TableCell>
              <TableCell>{candidate.team_name}</TableCell>
              <TableCell>{candidate.entitlement.role}: {candidate.entitlement.scopes.join(", ")}</TableCell>
              <TableCell>{candidate.binding_origin}</TableCell>
              <TableCell className="actions-cell">{canAdopt && <Button variant="outline" className="ghost-button compact" type="button" onClick={() => onAdopt(candidate)}>Adopt team</Button>}</TableCell>
            </TableRow>
          );
        })}</TableBody>
      </Table>
    </div>
  );
}
