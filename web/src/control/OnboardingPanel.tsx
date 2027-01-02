import { useCallback, useEffect, useRef, useState } from "react";
import type { ControlApi } from "../api";
import type { ProviderTestResult } from "../onboarding-types";
import { Button } from "../ui/primitives/button";
import { OnboardingSteps, onboardingStepName, useOnboardingRead } from "../ui/onboarding";

const setupPreference = "denseMem.controlGuidedSetup";

type OnboardingPanelProps = {
  api: ControlApi; teamID?: string;
  onOpen: (section: "sso" | "config" | "logs") => void;
};

function readDismissed() {
  try {
    return localStorage.getItem(setupPreference) === "dismissed";
  } catch {
    return false;
  }
}

export function OnboardingPanel(props: OnboardingPanelProps) {
  const [dismissed, setDismissed] = useState(readDismissed);
  const [saveFailed, setSaveFailed] = useState(false);

  function toggleSetup() {
    setDismissed(!dismissed);
    try {
      if (dismissed) localStorage.removeItem(setupPreference);
      else localStorage.setItem(setupPreference, "dismissed");
      setSaveFailed(false);
    } catch {
      setSaveFailed(true);
    }
  }

  return <div role={dismissed ? undefined : "region"} aria-label={dismissed ? undefined : "Guided setup"}
    className={dismissed ? "mb-3" : "mb-5 min-w-0 rounded-md border p-4"}>
    <div className="flex flex-wrap items-center justify-between gap-2">
      {!dismissed && <h2 className="font-semibold">Guided setup</h2>}
      <Button type="button" variant="ghost" size="sm" aria-expanded={!dismissed}
        aria-label={dismissed ? undefined : "Dismiss guided setup"} onClick={toggleSetup}>
        {dismissed ? "Show guided setup" : "Dismiss"}
      </Button>
    </div>
    {saveFailed && <p className="form-meta" role="status">This browser couldn’t save your choice. Guided setup may reset when you leave this page.</p>}
    {!dismissed && <OnboardingContent {...props} />}
  </div>;
}

function OnboardingContent({ api, teamID, onOpen }: OnboardingPanelProps) {
  const read = useCallback((signal: AbortSignal) => api.onboarding(teamID, signal), [api, teamID]);
  const { value, failed, retry } = useOnboardingRead(read);
  const [result, setResult] = useState<ProviderTestResult>();
  const [busy, setBusy] = useState(false);
  const [testFailed, setTestFailed] = useState(false);
  const pending = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => pending.current?.abort(), []);
  async function testProvider() {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller;
    setResult(undefined); setTestFailed(false); setBusy(true);
    try {
      const next = await api.testOnboardingProvider(controller.signal);
      if (!controller.signal.aborted) setResult(next);
    } catch {
      if (!controller.signal.aborted) setTestFailed(true);
    } finally {
      if (pending.current === controller) {
        pending.current = undefined;
        if (!controller.signal.aborted) setBusy(false);
      }
    }
  }
  function cancel() {
    pending.current?.abort(); pending.current = undefined; setBusy(false);
  }
  return <>
    <p className="form-meta">Use the existing team and credential screens. This checklist cannot create or link credentials.</p>
    {value ? <>
      <p className="form-meta">Control access: {value.viewer === "sso" ? "Administrator SSO session"
        : value.viewer === "token_session" ? "Control token session"
        : value.viewer === "control_token" ? "Direct Control token" : "Unknown"}</p>
      <OnboardingSteps steps={value.steps} />
    </> : failed
      ? <p role="alert">Setup status unavailable. You can still use Control administration.</p>
      : <p role="status">Checking setup…</p>}
    <div className="mt-3 flex flex-wrap gap-2">
      <Button variant="outline" size="sm" onClick={retry}>{failed ? "Retry setup status" : "Refresh setup status"}</Button>
      <Button variant="outline" size="sm" onClick={() => onOpen("config")}>Service settings</Button>
      <Button variant="outline" size="sm" onClick={() => onOpen("sso")}>Identity and token settings</Button>
      <Button variant="outline" size="sm" onClick={() => onOpen("logs")}>Private diagnostics</Button>
    </div>
    <details className="mt-4" onToggle={(event) => { if (!event.currentTarget.open) { cancel(); setResult(undefined); setTestFailed(false); } }}>
      <summary>Check provider compatibility</summary>
      <p className="form-meta">This explicit test sends one fixed synthetic item to the configured providers. It can use provider quota. It stores no memory and does not affect readiness. Grafana shows trends; private Control logs, Remember attempts and Equivalence diagnostics explain individual failures.</p>
      <div className="flex flex-wrap gap-2">
        <Button type="button" size="sm" disabled={busy} onClick={() => void testProvider()}>{result || testFailed ? "Retest providers" : "Test providers"}</Button>
        {busy && <Button type="button" variant="outline" size="sm" onClick={cancel}>Cancel provider test</Button>}
      </div>
      {busy && <p role="status">Testing providers…</p>}
      {testFailed && <p role="alert">Provider test could not return a result. Check private diagnostics and retest.</p>}
      {result && <div aria-live="polite" data-testid="onboarding-provider-result" data-run={result.run_id}>
        <p>Completed <time dateTime={result.completed_at}>{new Date(result.completed_at).toLocaleString()}</time>. Run <code>{result.run_id}</code>.</p>
        <ul>{result.steps.map((step) => <li key={step.id} data-step={step.id} data-state={step.state}>
          <strong>{onboardingStepName(step.id)}</strong> · {step.state} · {step.attempts} provider attempt{step.attempts === 1 ? "" : "s"}
          {step.state !== "verified" && <p>{step.reason.replaceAll("_", " ")}. {step.next_action}</p>}
        </li>)}</ul>
      </div>}
    </details>
  </>;
}
