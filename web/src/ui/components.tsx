import { Check, Copy, Info, Menu, PanelLeftClose, PanelLeftOpen, RefreshCw, X } from "lucide-react";
import { Component, FormEventHandler, ReactNode, RefObject, useEffect, useRef, useState } from "react";
import { Button } from "./primitives/button";
import { Input } from "./primitives/input";
import { Label } from "./primitives/label";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "./primitives/sheet";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "./primitives/tooltip";
import { portalHref } from "./navigation";
import { CommandPalette, DenseMemMark, type CommandItem, useLaserIndicator } from "./motion";
import type { ThemeName } from "./theme";
export type { ThemeName } from "./theme";

type BrandProps = { title: string; icon: ReactNode };
export type PortalNavItem = {
  id: string;
  label: string;
  icon: ReactNode;
  group?: string;
  active: boolean;
  disabled?: boolean;
  href?: string;
  onClick: () => void | Promise<unknown>;
};
type AuthShellProps = BrandProps & { theme: ThemeName; onSubmit: FormEventHandler<HTMLFormElement>; actions?: ReactNode; children: ReactNode };
type PortalShellProps = BrandProps & {
  theme: ThemeName;
  topbarActions: ReactNode;
  navLabel: string;
  navItemsLabel: string;
  navItems: PortalNavItem[];
  commandItems?: CommandItem[];
  workspacePicker?: ReactNode;
  contextBar?: ReactNode;
  detailLabel: string;
  error?: string;
  children: ReactNode;
};
type SectionHeadingProps = { page?: boolean; title: ReactNode; subtitle?: ReactNode; meta?: ReactNode; actions?: ReactNode };
type SummaryCardProps = { label: ReactNode; value: ReactNode; detail?: ReactNode; tone?: "neutral" | "warning" | "danger" };
type FieldRowProps = { label: ReactNode; htmlFor?: string; description?: ReactNode; children: ReactNode };
export function CreatedCredentialNotice({ apiKey, inputRef, onDismiss }: { inputRef: RefObject<HTMLInputElement | null>; apiKey: string; onDismiss: () => void }) {
  return (
    <SecretBox
      valueRef={inputRef}
      value={apiKey}
      valueLabel="Generated API key"
      copyLabel="Copy API key"
      dismissLabel="Dismiss API key"
      onDismiss={onDismiss}
    />
  );
}

type SecretBoxProps = { valueRef?: RefObject<HTMLInputElement | null>; value: string; valueLabel: string; copyLabel: string; dismissLabel: string; onDismiss: () => void };
type InfoTooltipProps = { label: string; children: ReactNode };
type LoadingStateProps = { label?: string; compact?: boolean };

export function Brand({ title, icon }: BrandProps) {
  return <div className="brand-row"><span className="brand-mark">{icon}</span><div className="brand-title"><strong>Dense-Mem</strong><span>{title.includes("Control") ? "Control" : "Knowledge"}</span></div></div>;
}

export function AuthShell({ theme, title, icon, actions, children, onSubmit }: AuthShellProps) {
  const control = title.includes("Control");
  return <main className="auth-shell" data-theme={theme}>
    <div className="auth-brand"><Brand title={title} icon={icon} />{actions}</div>
    <div className="auth-layout">
      <section className="auth-introduction" aria-label="Welcome">
        <h1>{control ? "A clear view of your memory service." : "Find the context that matters."}</h1>
        <p>{control ? "Manage teams, access, and memory operations in one workspace." : "Explore evidence, follow connections, and understand what your team knows."}</p>
        <div className="auth-provenance" aria-hidden="true"><DenseMemMark size={18} /><span>Evidence</span><i /><span>Topics</span><i /><span>Context</span></div>
      </section>
      <section className="auth-panel" aria-label={title}>
        <div><h2>{control ? "Sign in to Control" : "Sign in to Knowledge"}</h2><p className="section-subtitle">{control ? "Use your control token or an available identity provider." : "Use an API key or your organization’s sign-in."}</p></div>
        <form onSubmit={onSubmit}>{children}</form>
      </section>
    </div>
    <p className="auth-footer">Dense-Mem · Evidence with context</p>
  </main>;
}

export function PortalShell({ theme, title, icon, topbarActions, navLabel, navItemsLabel, navItems, commandItems = [], workspacePicker, contextBar, detailLabel, error, children }: PortalShellProps) {
  const storageKey = title.includes("Control") ? "denseMem.controlSidebar" : "denseMem.userSidebar";
  const [collapsed, setCollapsed] = useState(() => localStorage.getItem(storageKey) === "collapsed");
  const [mobileOpen, setMobileOpen] = useState(false);
  const railLaser = useLaserIndicator<HTMLElement>('[aria-current="page"]', "vertical");
  const active = navItems.find((item) => item.active);
  const previousPage = useRef(active?.id);
  useEffect(() => {
    if (previousPage.current === active?.id) return;
    previousPage.current = active?.id;
    const frame = requestAnimationFrame(() => document.getElementById("portal-content")?.focus());
    return () => cancelAnimationFrame(frame);
  }, [active?.id]);
  const groups = [...new Set(navItems.map((item) => item.group ?? "Workspace"))];
  function toggleSidebar() { setCollapsed((current) => { localStorage.setItem(storageKey, current ? "expanded" : "collapsed"); return !current; }); }
  function navigation(mobile: boolean) {
    return <nav ref={mobile ? undefined : railLaser.containerRef} className="rail-tabs" aria-label={navItemsLabel}>
      {groups.map((group) => <div className="nav-group" key={group}>
        <p className="nav-group-label">{group}</p>
        {navItems.filter((item) => (item.group ?? "Workspace") === group).map((item) => <TabButton key={item.id} {...item}
          collapsed={!mobile && collapsed} onClick={async () => { const result = await item.onClick(); if (mobile && result !== false) setMobileOpen(false); }} />)}
      </div>)}
      {!mobile && <span ref={railLaser.indicatorRef} className="laser-indicator laser-vertical" hidden aria-hidden="true" />}
    </nav>;
  }
  const brand = <Brand title={title} icon={icon} />;
  const commands = [...navItems.filter((item) => !item.disabled).map((item) => ({ id: item.id, label: item.label, group: item.group, onSelect: item.onClick })), ...commandItems];
  return <TooltipProvider delayDuration={250}><main className="app-shell" data-theme={theme} data-sidebar-collapsed={collapsed}>
    <a className="skip-link" href={`${window.location.pathname}${window.location.search}#portal-content`}>Skip to content</a>
    <aside className="primary-rail" aria-label={navLabel}>
      <div className="rail-brand">{brand}</div>
      {workspacePicker && <div className="sidebar-workspace">{workspacePicker}</div>}
      {navigation(false)}
      <div className="sidebar-footer"><span>{title.includes("Control") ? "Service workspace" : "Memory workspace"}</span><Button variant="ghost" size="icon" onClick={toggleSidebar} aria-label={collapsed ? "Expand navigation" : "Collapse navigation"} aria-expanded={!collapsed}>{collapsed ? <PanelLeftOpen aria-hidden="true" /> : <PanelLeftClose aria-hidden="true" />}</Button></div>
    </aside>
    <div className="portal-main">
      <header className="topbar">
        <Button className="mobile-nav-trigger hidden max-md:inline-flex" variant="ghost" size="icon" aria-label="Open navigation" onClick={() => setMobileOpen(true)}><Menu aria-hidden="true" /></Button>
        <div className="topbar-context">{contextBar}<span className="breadcrumb-separator" aria-hidden="true">/</span><strong>{active?.label ?? "Workspace"}</strong></div>
        <div className="topbar-actions"><CommandPalette items={commands} />{topbarActions}</div>
      </header>
      <div className="portal-content" id="portal-content" tabIndex={-1}>
        {error && <div className="banner error" role="alert">{error}</div>}
        <section className="detail-pane" aria-label={detailLabel}>{children}</section>
      </div>
    </div>
    <Sheet open={mobileOpen} onOpenChange={setMobileOpen}><SheetContent className="mobile-navigation w-[min(310px,88vw)] max-w-none gap-0 bg-card p-0" side="left"><SheetHeader className="sr-only"><SheetTitle>{navLabel}</SheetTitle><SheetDescription>Choose a section of your workspace.</SheetDescription></SheetHeader><div className="rail-brand">{brand}</div>{error && <div className="banner error" role="alert">{error}</div>}{workspacePicker && <div className="sidebar-workspace">{workspacePicker}</div>}{navigation(true)}</SheetContent></Sheet>
  </main></TooltipProvider>;
}

export function TabButton({ active, collapsed, disabled, icon, label, href, onClick }: { active: boolean; collapsed?: boolean; disabled?: boolean; icon: ReactNode; label: string; href?: string; onClick: () => void | Promise<unknown> }) {
  const link = <a className={active ? "rail-tab-button active" : "rail-tab-button"} href={disabled ? undefined : href ?? portalHref({ section: label.toLowerCase().replaceAll(" ", "-") })}
    aria-current={active ? "page" : undefined} aria-disabled={disabled || undefined} tabIndex={disabled ? -1 : undefined} title={collapsed ? undefined : label}
    onClick={(event) => { if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey && event.button === 0) { event.preventDefault(); if (!disabled) void onClick(); } }}>
    {icon}<span className={collapsed ? "sr-only" : undefined}>{label}</span>
  </a>;
  return collapsed ? <Tooltip><TooltipTrigger asChild>{link}</TooltipTrigger><TooltipContent side="right" sideOffset={8}>{label}</TooltipContent></Tooltip> : link;
}

export function SectionHeading({ page, title, subtitle, meta, actions }: SectionHeadingProps) {
  const Heading = page ? "h1" : "h2";
  return (
    <div className="section-heading">
      <div className="section-title-stack">
        <Heading>{title}</Heading>
        {subtitle && <p className="section-subtitle">{subtitle}</p>}
      </div>
      {actions ?? (meta !== undefined && meta !== null ? <span className="section-meta">{meta}</span> : null)}
    </div>
  );
}

export function SummaryCard({ label, value, detail, tone = "neutral" }: SummaryCardProps) {
  return (
    <div className={`summary-item ${tone}`}>
      <span>{label}</span>
      <strong>{value}</strong>
      {detail && <small>{detail}</small>}
    </div>
  );
}

export function LoadingState({ label = "Loading", compact = false }: LoadingStateProps) {
  return (
    <div
      className={compact ? "table-placeholder loading-state compact" : "table-placeholder loading-state"}
      role="status"
      aria-live="polite"
    >
      <span className="loading-orbit" aria-hidden="true" />
      <span className="loading-copy">{label}</span>
      <span className="loading-skeleton" aria-hidden="true">
        <span />
        <span />
        <span />
      </span>
    </div>
  );
}

export function SecretBox({ valueRef, value, valueLabel, copyLabel, dismissLabel, onDismiss }: SecretBoxProps) {
  const [copied, setCopied] = useState(false);
  const localRef = useRef<HTMLInputElement>(null);
  const inputRef = valueRef ?? localRef;
  const secret = value.trim();

  useEffect(() => {
    if (!copied) {
      return;
    }
    const timeout = window.setTimeout(() => setCopied(false), 2000);
    return () => window.clearTimeout(timeout);
  }, [copied]);

  async function copySecret() {
    setCopied(await writeClipboardText(secret, inputRef.current));
  }

  return (
    <div className="secret-box" role="status">
      <Input
        ref={inputRef}
        className="secret-value"
        value={secret}
        readOnly
        aria-label={valueLabel}
        spellCheck={false}
        onFocus={(event) => event.currentTarget.select()}
      />
      <div className="secret-actions">
        <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label={copyLabel} onClick={() => void copySecret()}>
          {copied ? <Check size={17} aria-hidden="true" /> : <Copy size={17} aria-hidden="true" />}
        </Button>
        <Button variant="ghost" size="icon" className="icon-button" type="button" aria-label={dismissLabel} onClick={onDismiss}>
          <X size={17} aria-hidden="true" />
        </Button>
      </div>
    </div>
  );
}

export function InfoTooltip({ label, children }: InfoTooltipProps) {
  const [open, setOpen] = useState(false);
  return <TooltipProvider delayDuration={150}><Tooltip open={open} onOpenChange={setOpen}>
    <TooltipTrigger asChild><Button type="button" variant="ghost" size="icon-sm" className="info-tooltip-trigger" aria-label={label} onClick={(event) => {
      // Radix dismisses tooltips on click, but info buttons must also open on touch.
      event.preventDefault();
      setOpen(true);
    }}><Info size={14} aria-hidden="true" /></Button></TooltipTrigger>
    <TooltipContent className="info-tooltip-content" sideOffset={6}>{children}</TooltipContent>
  </Tooltip></TooltipProvider>;
}

// writeClipboardText falls back to selecting text when the Clipboard API is
// unavailable. A single-line input is selected directly; any other fallback
// element hosts a temporary textarea, because an input drops line breaks.
export async function writeClipboardText(text: string, fallback: HTMLInputElement | HTMLElement | null): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fall back to the selected text path below.
  }

  if (!fallback) {
    return false;
  }
  let target: HTMLInputElement | HTMLTextAreaElement;
  if (fallback instanceof HTMLInputElement) {
    target = fallback;
  } else {
    target = document.createElement("textarea");
    target.value = text;
    target.readOnly = true;
    target.tabIndex = -1;
    target.className = "sr-only";
    target.setAttribute("aria-hidden", "true");
    fallback.appendChild(target);
  }
  try {
    target.focus();
    target.select();
    target.setSelectionRange(0, text.length);
    return document.execCommand("copy");
  } catch {
    return false;
  } finally {
    if (target !== fallback) target.remove();
  }
}

export function FieldRow({ label, htmlFor, description, children }: FieldRowProps) {
  return (
    <div className="setting-row">
      <div className="setting-label"><Label htmlFor={htmlFor}>{label}</Label>{description && <p id={htmlFor ? `${htmlFor}-help` : undefined}>{description}</p>}</div>
      <div className="field-control">{children}</div>
    </div>
  );
}

export function UsageMeter({ label, value, limit, detail }: { label: string; value: number; limit: number; detail?: ReactNode }) {
  const percent = limit > 0 ? Math.max(0, Math.min(100, value / limit * 100)) : null;
  return <div className="usage-meter">
    <div className="usage-meter-heading"><span>{label}</span><strong>{value.toLocaleString()} <span>/ {limit.toLocaleString()}</span></strong></div>
    {percent !== null && <div className="usage-meter-track" role="progressbar" aria-label={label} aria-valuemin={0} aria-valuemax={100} aria-valuenow={percent} aria-valuetext={`${value.toLocaleString()} of ${limit.toLocaleString()}`}><span style={{ width: `${percent}%` }} /></div>}
    {detail && <p className="form-meta">{detail}</p>}
  </div>;
}

type PanelErrorBoundaryState = { hasError: boolean };

// PanelErrorBoundary contains a failed lazy panel, such as a chunk removed by a
// deploy, so the rest of the portal stays usable. React caches a rejected lazy
// import, so recovery needs a reload.
export class PanelErrorBoundary extends Component<{ children: ReactNode }, PanelErrorBoundaryState> {
  state: PanelErrorBoundaryState = { hasError: false };

  static getDerivedStateFromError(): PanelErrorBoundaryState {
    return { hasError: true };
  }

  render() {
    if (this.state.hasError) {
      return (
        <section className="surface">
          <SectionHeading title="Panel unavailable" />
          <p className="field-error" role="alert">This panel could not load.</p>
          <Button variant="outline" className="ghost-button" type="button" onClick={() => window.location.reload()}>
            <RefreshCw size={17} aria-hidden="true" />
            Reload
          </Button>
        </section>
      );
    }
    return this.props.children;
  }
}
