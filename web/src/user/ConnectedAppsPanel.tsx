import { useCallback, useEffect, useRef, useState } from "react";
import { RefreshCw, Trash2 } from "lucide-react";
import { Button } from "../ui/primitives/button";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../ui/primitives/table";
import { LoadingState, SectionHeading } from "../ui/components";
import { useConfirmation } from "../ui/confirmation";
import { ApiError, OAuthGrant, UserApi } from "./api";

export function ConnectedAppsPanel({ api }: { api: UserApi }) {
  const confirm = useConfirmation();
  const [grants, setGrants] = useState<OAuthGrant[] | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const [revokingId, setRevokingId] = useState("");
  const requestId = useRef(0);

  const load = useCallback(async () => {
    const request = ++requestId.current;
    setLoading(true);
    setError("");
    setMessage("");
    try {
      const next = await api.oauthGrants();
      if (request === requestId.current) setGrants(next);
    } catch (err) {
      if (request === requestId.current) setError(readError(err));
    } finally {
      if (request === requestId.current) setLoading(false);
    }
  }, [api]);

  // A list request started before a revocation finished may still hold the
  // revoked row; it is ignored, and the local removal stays exact.
  function invalidatePendingLoad() {
    requestId.current += 1;
    setLoading(false);
  }

  useEffect(() => {
    void load();
  }, [load]);

  async function revoke(grant: OAuthGrant) {
    if (!await confirm({
      title: "Revoke connected app?",
      description: `Revoke ${grant.client_name}? It loses access to this team's memory immediately and must be authorized again to reconnect.`,
      confirmLabel: "Revoke access",
      destructive: true,
    })) {
      return;
    }
    setRevokingId(grant.id);
    setError("");
    setMessage("");
    try {
      await api.revokeOAuthGrant(grant.id);
      invalidatePendingLoad();
      setGrants((current) => current?.filter((item) => item.id !== grant.id) ?? current);
      setMessage(`${grant.client_name} was revoked.`);
    } catch (err) {
      if (err instanceof ApiError && err.status === 404) {
        invalidatePendingLoad();
        setGrants((current) => current?.filter((item) => item.id !== grant.id) ?? current);
        setError("This connection was already revoked or has expired.");
      } else {
        setError(readError(err));
      }
    } finally {
      setRevokingId("");
    }
  }

  return (
    <section className="surface">
      <p>API keys save private notes only to their own space. Personal key owners can change read access to their team’s private SSO notes without reconnecting apps.</p>
      <SectionHeading page
        title="Connected apps"
        subtitle="Applications you authorized through OAuth for this team. Revoking one stops its access immediately."
        actions={(
          <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label="Refresh connected apps" disabled={loading} onClick={() => void load()}>
            <RefreshCw size={16} aria-hidden="true" />
          </Button>
        )}
      />
      {error && <div className="banner error" role="alert">{error}</div>}
      {message && <div className="banner neutral" role="status">{message}</div>}
      {grants === null ? (
        loading ? <LoadingState label="Loading connected apps" compact /> : null
      ) : grants.length === 0 ? (
        <div className="table-placeholder">No connected apps. Applications you authorize through OAuth appear here.</div>
      ) : (
        <div className="table-wrap">
          <Table className="data-table">
            <TableHeader>
              <TableRow>
                <TableHead>Application</TableHead>
                <TableHead>Resource</TableHead>
                <TableHead>Access</TableHead>
                <TableHead>Signed in with</TableHead>
                <TableHead>Last used</TableHead>
                <TableHead>Expires</TableHead>
                <TableHead className="actions-cell">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {grants.map((grant) => (
                <TableRow key={grant.id}>
                  <TableCell>{grant.client_name}</TableCell>
                  <TableCell><code>{grant.resource}</code></TableCell>
                  <TableCell>{grant.scopes.join(", ") || "none"}</TableCell>
                  <TableCell>{grant.auth_source === "sso" ? "SSO" : "Team key"}</TableCell>
                  <TableCell>{grant.last_used_at ? formatDate(grant.last_used_at) : "Never"}</TableCell>
                  <TableCell>{formatDate(grant.expires_at)}</TableCell>
                  <TableCell className="actions-cell">
                    <Button variant="ghost-destructive" size="sm" type="button" aria-label={`Revoke ${grant.client_name} for ${grant.resource}`} disabled={revokingId !== ""} onClick={() => void revoke(grant)}>
                      <Trash2 size={16} aria-hidden="true" />
                      Revoke
                    </Button>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
    </section>
  );
}

function readError(error: unknown): string {
  return error instanceof Error && error.message ? error.message : "Request failed.";
}

function formatDate(value: string): string {
  return new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" }).format(new Date(value));
}
