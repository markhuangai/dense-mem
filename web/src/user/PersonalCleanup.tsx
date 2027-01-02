import { useEffect, useState } from "react";
import { Button } from "../ui/primitives/button";
import { useConfirmation } from "../ui/confirmation";
import type { CleanupItem, UserApi, UserCredential } from "./api";

export function PersonalCleanup({ api, credentials }: { api: UserApi; credentials: UserCredential[] }) {
  const [items, setItems] = useState<CleanupItem[]>([]);
  const [offset, setOffset] = useState(0);
  const [revision, setRevision] = useState(0);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");
  const confirm = useConfirmation();
  useEffect(() => {
    const controller = new AbortController();
    setBusy(true);
    setError("");
    api.personalCleanup(offset, controller.signal).then((page) => {
      if (!controller.signal.aborted) setItems(page);
    }).catch(() => {
      if (!controller.signal.aborted) setError("Could not load cleanup status. Try refreshing.");
    }).finally(() => {
      if (!controller.signal.aborted) setBusy(false);
    });
    return () => controller.abort();
  }, [api, offset, revision, credentials.length]);

  async function finish(item: CleanupItem) {
    if (!await confirm({
      title: item.operation_id ? "Retry erasure?" : "Finish permanent deletion?",
      description: "Only this key’s own private notes will be erased. Your SSO notes and shared memory will stay.",
      confirmLabel: item.operation_id ? "Retry erasure" : "Delete key and erase its notes",
      destructive: true,
    })) return;
    setBusy(true);
    setError("");
    try {
      if (item.operation_id) await api.retryCleanup(item.operation_id);
      else await api.revokeSSOCredential(item.credential_id);
      setMessage("Cleanup requested. Refresh to check its progress.");
      setRevision((value) => value + 1);
    } catch {
      setError("Could not confirm the request. Refresh before retrying.");
    } finally {
      setBusy(false);
    }
  }

  return <section aria-label="Cleanup">
    <h3>Cleanup</h3>
    {error && <p role="alert">{error}</p>}
    {message && <p role="status">{message}</p>}
    {!error && !busy && !items.length && <p>No cleanup requests on this page.</p>}
    {items.map((item) => <div key={item.credential_id} className="button-row">
      <code>{item.credential_id}</code>
      <span>{item.status.replaceAll("_", " ")}</span>
      {item.operation_id && <Button variant="outline" disabled={busy} onClick={async () => {
        if (!item.operation_id) return;
        try {
          const status = await api.cleanupStatus(item.operation_id);
          setMessage(`Operation ${item.operation_id} · ${status}`);
        } catch {
          setError("Could not load this operation.");
        }
      }}>View status</Button>}
      {(item.can_retry || item.status === "missing_key") && <Button variant="outline" disabled={busy} onClick={() => void finish(item)}>
        {item.operation_id ? "Retry erasure" : "Finish deletion"}
      </Button>}
    </div>)}
    <div className="button-row">
      <Button variant="outline" disabled={busy} onClick={() => setRevision((value) => value + 1)}>Refresh cleanup</Button>
      {offset > 0 && <Button variant="outline" disabled={busy} onClick={() => setOffset(offset - 20)}>Previous</Button>}
      {items.length === 20 && <Button variant="outline" disabled={busy} onClick={() => setOffset(offset + 20)}>Next</Button>}
    </div>
  </section>;
}
