import { useEffect, useState } from "react";
import type { OnboardingStep } from "../onboarding-types";

const stepNames: Record<string, string> = {
  team: "Team", credential: "Credentials", provider: "Chat and embeddings",
  ingress: "Public resource", oauth: "OAuth and token policy", employee_sso: "Employee sign-in",
  control_sso: "Control sign-in", decision_provider: "Typed Decisions", client_installation: "Client installation", client: "Client connection",
  structured_chat_and_security: "Structured chat and security review", semantic_assessment: "Semantic assessment",
  embedding: "Embeddings",
};

export function onboardingStepName(id: string) { return stepNames[id] ?? id; }

export function OnboardingSteps({ steps }: { steps: OnboardingStep[] }) {
  return <ol aria-label="Setup checklist" className="grid gap-2">
    {steps.map((step) => <li key={step.id} data-step={step.id} data-state={step.state}>
      <strong>{onboardingStepName(step.id)}</strong> · {step.state} {!step.required && "(optional)"}
      <p className="form-meta">{step.next_action}</p>
    </li>)}
  </ol>;
}

export function useOnboardingRead<T>(load: (signal: AbortSignal) => Promise<T>) {
  const [version, refresh] = useState(0);
  const [view, setView] = useState<{ source: typeof load; version: number; value?: T; failed?: boolean }>();
  useEffect(() => {
    const controller = new AbortController();
    void load(controller.signal).then((value) => {
      if (!controller.signal.aborted) setView({ source: load, version, value });
    }, () => {
      if (!controller.signal.aborted) setView({ source: load, version, failed: true });
    });
    return () => controller.abort();
  }, [load, version]);
  const current = view?.source === load && view.version === version ? view : undefined;
  return { value: current?.value, failed: current?.failed ?? false, retry: () => refresh((previous) => previous + 1) };
}
