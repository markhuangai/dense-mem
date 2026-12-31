import { credentialExpiryInput, formatCredentialExpiry } from "../credentialExpiry";
import { useConfirmation } from "../ui/confirmation";
import { ResponsiveInspector } from "../ui/inspector";
import { useViewTransition, useUnsavedChanges } from "../ui/navigation";
import { Input } from "../ui/primitives/input";
import { Textarea } from "../ui/primitives/textarea";
import { Button } from "../ui/primitives/button";
import { Table, TableHeader, TableRow, TableHead, TableBody, TableCell } from "../ui/primitives/table";
import { FormEvent, useCallback, useEffect, useRef, useState } from "react";
import { Pencil, Plus, RefreshCw, Trash2 } from "lucide-react";
import { CreateCredentialInput, CreatedCredential, UserApi, UserCredential, UserSession, UserTeam } from "./api";
import { isAbortError } from "../http";
import { FieldRow, LoadingState, CreatedCredentialNotice, SectionHeading } from "../ui/components";
import { CredentialPermissionCheckboxes, normalizeCredentialScopes } from "../credentialPermissions";

export function TeamManagementPanel(props: Parameters<typeof TeamManagementInventory>[0]) {
  return <TeamManagementInventory key={props.session.team.id} {...props} />;
}

function TeamManagementInventory({
  api,
  session,
  onTeamUpdated,
  resetVersion = 0,
  onRefresh,
  refreshError,
  refreshing = false,
}: {
  api: UserApi;
  session: UserSession;
  onTeamUpdated: (team: UserTeam) => void;
  resetVersion?: number;
  onRefresh?: () => void;
  refreshError?: string;
  refreshing?: boolean;
}) {
  const confirm = useConfirmation();
  const transition = useViewTransition();
  const [editor, setEditor] = useState<"details" | "create">();
  const [teamName, setTeamName] = useState(session.team.name);
  const [teamDescription, setTeamDescription] = useState(session.team.description ?? "");
  const [credentials, setCredentials] = useState<UserCredential[]>([]);
  const [total, setTotal] = useState<number | null>(null);
  const [nameFilter, setNameFilter] = useState("");
  const nameQuery = nameFilter.trim().toLowerCase();
  const matchingIDs = new Set(credentials.filter((credential) => credential.name.toLowerCase().includes(nameQuery)).map((credential) => credential.id));
  const generatedKey = useRef<HTMLInputElement>(null);
  const createButton = useRef<HTMLButtonElement>(null);
  const [createdCredential, setCreatedCredential] = useState<CreatedCredential | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const [creating, setCreating] = useState(false);
  const [teamBusy, setTeamBusy] = useState(false);
  const [savingCredentialId, setSavingCredentialId] = useState("");
  const [savingScopesCredentialId, setSavingScopesCredentialId] = useState("");
  const [rotatingCredentialId, setRotatingCredentialId] = useState("");
  const [deletingCredentialId, setDeletingCredentialId] = useState("");

  useUnsavedChanges(teamName !== session.team.name || teamDescription !== (session.team.description ?? ""));

  const loadRequest = useRef(0);
  const loadController = useRef<AbortController | null>(null);
  const loadCredentials = useCallback(async () => {
    const request = ++loadRequest.current;
    loadController.current?.abort();
    const controller = new AbortController();
    loadController.current = controller;
    setLoading(true);
    setError("");
    try {
      const page = await api.listTeamCredentials(controller.signal);
      if (request !== loadRequest.current) return;
      setCredentials(page.data);
      setTotal(page.pagination.total);
    } catch (err) {
      if (request === loadRequest.current && !isAbortError(err)) setError(readError(err));
    } finally {
      if (request === loadRequest.current) setLoading(false);
    }
  }, [api]);

  useEffect(() => {
    setTeamName(session.team.name);
    setTeamDescription(session.team.description ?? "");
  }, [session.team.id, session.team.name, session.team.description, resetVersion]);

  // Kept apart from the load, so a reload never hides a one-time key.
  useEffect(() => {
    setCreatedCredential(null);
  }, [api, session.team.id]);

  useEffect(() => {
    void loadCredentials();
    return () => { loadRequest.current += 1; loadController.current?.abort(); };
  }, [loadCredentials, session.team.id]);

  async function saveTeam(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedName = teamName.trim();
    if (trimmedName.length < 3) {
      setError("Team name must be at least 3 characters.");
      return;
    }
    if (!await confirm({ title: "Save team details?", description: `Update ${session.team.name} to ${trimmedName} for all members?`, confirmLabel: "Save team" })) return;
    setTeamBusy(true);
    setError("");
    try {
      onTeamUpdated(await api.updateTeam({ name: trimmedName, description: teamDescription.trim() }));
      setEditor(undefined);
    } catch (err) {
      setError(readError(err));
    } finally {
      setTeamBusy(false);
    }
  }

  async function updateCredentialName(credentialId: string, name: string) {
    const credential = credentials.find((item) => item.id === credentialId);
    if (credential?.role !== "member") {
      return;
    }
    const trimmedName = name.trim();
    if (!trimmedName) {
      setError("Credential name is required.");
      return;
    }
    setSavingCredentialId(credentialId);
    setError("");
    try {
      const updated = await api.updateTeamCredential(credentialId, { name: trimmedName });
      setCredentials((current) => current.map((item) => (item.id === credentialId ? updated : item)));
    } catch (err) {
      setError(readError(err));
    } finally {
      setSavingCredentialId("");
    }
  }

  async function updateCredentialScopes(credentialId: string, scopes: string[]) {
    const credential = credentials.find((item) => item.id === credentialId);
    if (credential?.role !== "member") {
      return;
    }
    setSavingScopesCredentialId(credentialId);
    setError("");
    try {
      const updated = await api.updateTeamCredential(credentialId, { scopes });
      setCredentials((current) => current.map((item) => (item.id === credentialId ? updated : item)));
    } catch (err) {
      setError(readError(err));
    } finally {
      setSavingScopesCredentialId("");
    }
  }

  async function rotateCredential(credentialId: string) {
    const credential = credentials.find((item) => item.id === credentialId);
    if (!credential || credential.role !== "member") {
      return;
    }
    if (!await confirm({ title: `Rotate ${credential.name}?`, description: "The old secret will stop working. All browsers and apps connected with this key will need to reconnect. Its notes and permissions will stay the same.", confirmLabel: "Rotate key", destructive: true })) {
      return;
    }
    setRotatingCredentialId(credentialId);
    setError("");
    try {
      const rotated = await api.rotateTeamCredential(credentialId, {
        name: credential.name,
        rate_limit: credential.rate_limit,
        expires_at: credential.expires_at ?? undefined,
      });
      setCreatedCredential(rotated);
      await loadCredentials();
    } catch (err) {
      setError(readError(err));
    } finally {
      setRotatingCredentialId("");
    }
  }

  async function deleteCredential(credentialId: string) {
    const credential = credentials.find((item) => item.id === credentialId);
    if (!credential || credential.role !== "member") {
      return;
    }
    if (!await confirm({ title: `Permanently delete ${credential.name}?`, description: "The key and its connections will stop working now. Its own private notes will be permanently erased. Transfer review or a copy hold may delay completion. The owner’s SSO notes, shared memory and other keys will remain.", confirmLabel: "Delete key and erase its notes", destructive: true })) {
      return;
    }
    setDeletingCredentialId(credentialId);
    setError("");
    try {
      await api.deleteTeamCredential(credentialId);
      await loadCredentials();
    } catch (err) {
      setError(readError(err));
    } finally {
      setDeletingCredentialId("");
    }
  }

  return (
    <section className="surface team-management-surface">
      <div className="surface-section">
        <SectionHeading page title="Team" meta={credentialRoleLabel(session.membership.role)} />
        {createdCredential && <CreatedCredentialNotice inputRef={generatedKey} apiKey={createdCredential.api_key} onDismiss={() => setCreatedCredential(null)} />}
        {error && <div className="banner error" role="alert">{error}</div>}
        <h3>{session.team.name}</h3><p>{session.team.description}</p>
        <Button variant="outline" onClick={() => { setError(""); setEditor("details"); }}>Edit team</Button>
        <ResponsiveInspector compact open={editor === "details"} title="Edit team" onOpenChange={(open) => {
          if (!open && !teamBusy) void transition(() => {
            setTeamName(session.team.name);
            setTeamDescription(session.team.description ?? "");
            setEditor(undefined);
          });
        }}>
        {(error || refreshError) && <p role="alert">{error || refreshError}</p>}
        {onRefresh && <Button variant="outline" disabled={teamBusy || refreshing} onClick={onRefresh}>Reload team details</Button>}
        <form className="edit-grid" onSubmit={saveTeam}>
          <FieldRow label="Name" htmlFor="user-team-name">
            <Input id="user-team-name" value={teamName} disabled={teamBusy || refreshing} onChange={(event) => setTeamName(event.target.value)} />
          </FieldRow>
          <FieldRow label="Description" htmlFor="user-team-description">
            <Textarea id="user-team-description" value={teamDescription} disabled={teamBusy || refreshing} onChange={(event) => setTeamDescription(event.target.value)} />
          </FieldRow>
          <div className="button-row span">
            <Button variant="default" className="primary-button" type="submit" disabled={teamBusy || refreshing}>
              <Pencil size={16} aria-hidden="true" />
              Save team
            </Button>
          </div>
        </form>
        </ResponsiveInspector>
      </div>


      <div className="surface-section">
        <SectionHeading
          title="Credentials"
          actions={(
            <div className="button-row">
              <span>{total}</span>
              <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label="Refresh credentials" disabled={loading} onClick={() => void loadCredentials()}>
                <RefreshCw size={16} aria-hidden="true" />
              </Button>
            </div>
          )}
        />
        <Button ref={createButton} disabled={loading || creating || Boolean(createdCredential)} onClick={() => setEditor("create")}>New member credential</Button>
        <ResponsiveInspector compact title={`New credential · ${session.team.name}`} open={editor === "create"} restoreFocus={() => (generatedKey.current ?? createButton.current)?.focus()} onOpenChange={(open) => {
          if (!open && !creating) void transition(() => setEditor(undefined));
        }}>
        <p>Team-managed key · {session.team.name}. This key has its own private notes and cannot read anyone’s SSO notes. It keeps working when its creator leaves.</p>
        <ManagedCredentialCreateForm
          disabled={loading || creating}
          onCreate={async (input) => {
            setCreating(true);
            try {
              const created = await api.createTeamCredential({
                ...input, expected_team_id: session.team.id, expected_membership_id: session.membership.membership_id,
              });
              setCreatedCredential(created);
              setEditor(undefined);
              await loadCredentials();
            } finally {
              setCreating(false);
            }
          }}
        />
        </ResponsiveInspector>
        <FieldRow label="Filter credential names" htmlFor="credential-name-filter">
          <Input id="credential-name-filter" type="search" value={nameFilter} onChange={(event) => setNameFilter(event.target.value)} />
        </FieldRow>
        {total !== null && nameQuery && <p>{matchingIDs.size} of {total} credentials shown</p>}
        {loading && <LoadingState label="Loading credentials" />}
        <div className="min-w-0" aria-busy={loading} inert={loading} hidden={total === null}>
          <ManagedCredentialTable
            credentials={credentials}
            matchingIDs={matchingIDs}
            savingCredentialId={savingCredentialId}
            savingScopesCredentialId={savingScopesCredentialId}
            rotatingCredentialId={rotatingCredentialId}
            deletingCredentialId={deletingCredentialId}
            onRename={(credentialId, name) => void updateCredentialName(credentialId, name)}
            onScopesChange={(credentialId, scopes) => void updateCredentialScopes(credentialId, scopes)}
            onRotate={(credentialId) => void rotateCredential(credentialId)}
            onDelete={(credentialId) => void deleteCredential(credentialId)}
          />
        </div>
      </div>
    </section>
  );
}

function ManagedCredentialCreateForm({
  disabled,
  onCreate,
}: {
  disabled: boolean;
  onCreate: (input: CreateCredentialInput) => Promise<void>;
}) {
  const [name, setName] = useState("member credential");
  const [scopes, setScopes] = useState<string[]>(["read", "write"]);
  const [rateLimit, setRateLimit] = useState("120");
  const [expiresAt, setExpiresAt] = useState("");
  const [error, setError] = useState("");

  useUnsavedChanges(expiresAt !== "" || name !== "member credential" || rateLimit !== "120" || scopes.join(",") !== "read,write");

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (disabled) return;
    const trimmedName = name.trim();
    if (!trimmedName) {
      setError("Credential name is required.");
      return;
    }
    const parsedRateLimit = Number.parseInt(rateLimit, 10);
    if (!Number.isFinite(parsedRateLimit) || parsedRateLimit <= 0) {
      setError("Rate limit must be greater than zero.");
      return;
    }
    setError("");
    try {
      const expiry = credentialExpiryInput(expiresAt);
      await onCreate({
        name: trimmedName,
        scopes: normalizeCredentialScopes(scopes),
        rate_limit: parsedRateLimit,
        ...(expiry ? { expires_at: expiry } : {}),
      });
      setName("member credential"); setRateLimit("120"); setExpiresAt(""); setScopes(["read", "write"]);
    } catch (err) {
      setError(readError(err));
    }
  }

  return (
    <form className="key-form" onSubmit={submit}>
      <FieldRow label="Credential name" htmlFor="managed-credential-name">
        <Input disabled={disabled} id="managed-credential-name" value={name} onChange={(event) => setName(event.target.value)} />
      </FieldRow>
      <FieldRow label="Permission">
        <CredentialPermissionCheckboxes
          scopes={scopes}
          disabled={disabled}
          ariaLabel="New member credential permissions"
          onChange={(nextScopes) => setScopes(normalizeCredentialScopes(nextScopes))}
        />
      </FieldRow>
      <FieldRow label="Rate limit" htmlFor="managed-credential-rate-limit">
        <Input disabled={disabled} id="managed-credential-rate-limit" inputMode="numeric" value={rateLimit} onChange={(event) => setRateLimit(event.target.value)} />
      </FieldRow>
      <FieldRow label="Expiration (UTC, optional)" htmlFor="managed-credential-expiry">
        <Input id="managed-credential-expiry" type="datetime-local" value={expiresAt} disabled={disabled} onChange={(event) => setExpiresAt(event.target.value)} />
      </FieldRow>
      {error && <p className="field-error span" role="alert">{error}</p>}
      <Button variant="default" className="primary-button span" type="submit" disabled={disabled}>
        <Plus size={16} aria-hidden="true" />
        Create member credential
      </Button>
    </form>
  );
}

function ManagedCredentialTable({
  credentials,
  matchingIDs,
  savingCredentialId,
  savingScopesCredentialId,
  rotatingCredentialId,
  deletingCredentialId,
  onRename,
  onScopesChange,
  onRotate,
  onDelete,
}: {
  matchingIDs: Set<string>;
  credentials: UserCredential[];
  savingCredentialId: string;
  savingScopesCredentialId: string;
  rotatingCredentialId: string;
  deletingCredentialId: string;
  onRename: (credentialId: string, name: string) => void;
  onScopesChange: (credentialId: string, scopes: string[]) => void;
  onRotate: (credentialId: string) => void;
  onDelete: (credentialId: string) => void;
}) {
  if (credentials.length === 0) {
    return <div className="table-placeholder">No credentials</div>;
  }

  return (
    <>
      {matchingIDs.size === 0 && <div className="table-placeholder">No matching credentials</div>}
      <div className="table-wrap" hidden={matchingIDs.size === 0}>
        <Table className="data-table key-table">
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead>Key</TableHead>
              <TableHead>Permission</TableHead>
              <TableHead>Role</TableHead>
              <TableHead>Expires (UTC)</TableHead>
              <TableHead>Last used</TableHead>
              <TableHead className="actions-cell">Actions</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {credentials.map((credential) => (
              <ManagedCredentialRow
                key={credential.id}
                credential={credential}
                hidden={!matchingIDs.has(credential.id)}
                saving={savingCredentialId === credential.id}
                savingScopes={savingScopesCredentialId === credential.id}
                rotating={rotatingCredentialId === credential.id}
                deleting={deletingCredentialId === credential.id}
                onRename={onRename}
                onScopesChange={onScopesChange}
                onRotate={onRotate}
                onDelete={onDelete}
              />
            ))}
          </TableBody>
        </Table>
      </div>
    </>
  );
}

function ManagedCredentialRow({
  credential,
  hidden,
  saving,
  savingScopes,
  rotating,
  deleting,
  onRename,
  onScopesChange,
  onRotate,
  onDelete,
}: {
  hidden: boolean;
  credential: UserCredential;
  saving: boolean;
  savingScopes: boolean;
  rotating: boolean;
  deleting: boolean;
  onRename: (credentialId: string, name: string) => void;
  onScopesChange: (credentialId: string, scopes: string[]) => void;
  onRotate: (credentialId: string) => void;
  onDelete: (credentialId: string) => void;
}) {
  const [draftName, setDraftName] = useState(credential.name);
  useUnsavedChanges(draftName !== credential.name);
  const trimmedDraft = draftName.trim();
  const isMember = credential.role === "member";
  const canEdit = isMember && credential.management !== "personal";
  const busy = saving || savingScopes || rotating || deleting;
  const unchanged = trimmedDraft === credential.name;

  useEffect(() => {
    setDraftName(credential.name);
  }, [credential.id, credential.name]);

  return (
    <TableRow hidden={hidden} inert={hidden}>
      <TableCell>
        {credential.management === "personal" && <small>Personal · owner managed</small>}
        <div className="credential-name-cell">
          <Input
            aria-label={`Credential name ${credential.name}`}
            value={draftName}
            disabled={!canEdit}
            onChange={(event) => setDraftName(event.target.value)}
          />
          <Button variant="ghost" size="icon"
            className="icon-button"
            type="button"
            aria-label={`Save credential ${credential.name}`}
            title={canEdit ? "Save credential" : "Managed by the owner or Control"}
            disabled={!canEdit || busy || unchanged || trimmedDraft.length === 0}
            onClick={() => onRename(credential.id, draftName)}
          >
            <Pencil size={16} aria-hidden="true" />
          </Button>
        </div>
      </TableCell>
      <TableCell><code>{displayKeySuffix(credential.key_suffix)}</code></TableCell>
      <TableCell>
        <CredentialPermissionCheckboxes
          scopes={credential.scopes}
          forceWrite={credential.role === "manager"}
          disabled={!canEdit || busy}
          ariaLabel={`Permissions for ${credential.name}`}
          className="compact"
          onChange={(scopes) => onScopesChange(credential.id, normalizeCredentialScopes(scopes))}
        />
      </TableCell>
      <TableCell>{credentialRoleLabel(credential.role)}</TableCell>
      <TableCell>{formatCredentialExpiry(credential.expires_at)}</TableCell>
      <TableCell>{credential.last_used_at ? formatDate(credential.last_used_at) : "Never"}</TableCell>
      <TableCell className="actions-cell">
        <div className="table-actions">
          <Button variant="ghost" size="icon"
            className="icon-button"
            type="button"
            aria-label={`Regenerate API key for credential ${credential.name}`}
            title={canEdit ? "Regenerate key" : "Managed by the owner or Control"}
            disabled={!canEdit || busy}
            onClick={() => onRotate(credential.id)}
          >
            <RefreshCw size={16} aria-hidden="true" />
          </Button>
          <Button variant="ghost-destructive" size="icon"
            className="icon-button"
            type="button"
            aria-label={`Delete credential ${credential.name}`}
            title={isMember ? "Delete credential" : "Managed from control portal"}
            disabled={!isMember || busy}
            onClick={() => onDelete(credential.id)}
          >
            <Trash2 size={16} aria-hidden="true" />
          </Button>
        </div>
      </TableCell>
    </TableRow>
  );
}

function readError(error: unknown): string {
  return error instanceof Error ? error.message : "Request failed.";
}

function displayKeySuffix(suffix: string | null): string {
  return suffix ? `******${suffix}` : "Unavailable";
}

function credentialRoleLabel(role: UserCredential["role"] | null | undefined): string {
  return role === "manager" ? "Manager" : "Member";
}

function formatDate(value: string): string {
  return new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" }).format(new Date(value));
}
