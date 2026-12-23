import { useCallback, useEffect, useRef, useState } from "react";
import { RefreshCw } from "lucide-react";
import { ControlApi, type PromptCacheConfig, type RecallConfig } from "../api";
import { LoadingState, SectionHeading } from "../ui/components";
import { useUnsavedChanges, useViewTransition } from "../ui/navigation";
import { Button } from "../ui/primitives/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../ui/primitives/dialog";
import { Label } from "../ui/primitives/label";
import { Switch } from "../ui/primitives/switch";

const en = {
  section: "Recall", summary: "Manage evidence-led follow-up searches.", title: "Multi-hop Recall",
  help: "Off by default for all teams. Turning this on can add model calls and follow-up searches. Changes apply to the next Recall on every replica, without a restart.",
  defaultOff: "Default: off (no saved value).", savedOn: "Saved: on.", savedOff: "Saved: off.",
  invalid: "The saved setting is invalid. Multi-hop Recall is off. Review and save either value to repair it.",
  refresh: "Refresh Recall settings", loading: "Loading Recall settings", saving: "Saving Recall settings",
  loadError: "Could not verify the current setting. Refresh before making changes.",
  saveError: "Could not confirm the save. Refresh to check the stored value before trying again.",
  saved: "Changes saved", review: "Review changes", submit: "Save config", cancel: "Keep editing",
  confirmOn: "Save multi-hop Recall as on for all teams?", confirmOff: "Save multi-hop Recall as off for all teams?",
};

const zh: typeof en = {
  section: "召回（Recall）", summary: "管理基于证据的后续搜索。", title: "多跳召回",
  help: "默认对所有团队关闭。开启后可能增加模型调用和后续搜索。保存后，各副本从下一次召回请求起生效，无需重启。",
  defaultOff: "默认关闭（尚未保存设置）。", savedOn: "已保存：开启。", savedOff: "已保存：关闭。",
  invalid: "已保存的设置无效，多跳召回已关闭。请选择开启或关闭，核对并保存以修复。",
  refresh: "刷新召回设置", loading: "正在读取召回设置", saving: "正在保存召回设置",
  loadError: "无法确认当前设置。请先刷新，再进行更改。",
  saveError: "无法确认是否保存成功。请先刷新并核实当前值，再决定是否重试。",
  saved: "设置已保存", review: "核对更改", submit: "保存设置", cancel: "继续编辑",
  confirmOn: "为所有团队开启多跳召回？", confirmOff: "为所有团队关闭多跳召回？",
};

export function recallSettingsCopy() {
  return /^zh(?:-|$)/i.test(navigator.language) ? zh : en;
}

export function promptCacheCopy() {
  return /^zh(?:-|$)/i.test(navigator.language) ? {
    ...zh, section: "提示缓存", title: "提示缓存", summary: "管理所有团队的模型请求缓存。",
    help: "默认关闭。关闭时，对支持的请求使用无断点的显式模式。开启后允许提供商采用默认策略。其他请求仍可能被缓存。宿主应用控制自己的对话。保存后从下一次操作起生效。",
    invalid: "保存的值无效。当前按关闭处理，请核对并保存以修复。",
    loading: "正在加载提示缓存设置", saving: "正在保存提示缓存设置", refresh: "刷新提示缓存设置",
    confirmOn: "为所有团队开启提示缓存？", confirmOff: "为所有团队关闭提示缓存？",
    supported: "支持控制", managed: "由提供商管理", generation: "默认生成模型", decision: "决策模型",
  } : {
    ...en, section: "Prompt caching", title: "Prompt caching", summary: "Manage model requests for all teams.",
    help: "Off by default. Off requests explicit caching without breakpoints on supported routes. On allows provider defaults. Provider-managed routes may still cache. The host controls its own conversations. Changes apply to the next operation.",
    invalid: "The saved setting is invalid. Requests default to off. Review and save either value to repair it.",
    loading: "Loading prompt caching settings", saving: "Saving prompt caching settings", refresh: "Refresh prompt caching settings",
    confirmOn: "Allow prompt caching for all teams?", confirmOff: "Request caching off for all teams?",
    supported: "switch applies", managed: "provider-managed", generation: "Default generation", decision: "Decision",
  };
}

export function PromptCachePanel({ api }: { api: ControlApi }) {
  return <ServiceSwitch api={api} cache />;
}

export function RecallConfigPanel({ api }: { api: ControlApi }) {
  return <ServiceSwitch api={api} cache={false} />;
}

function enabled(config: RecallConfig | PromptCacheConfig) {
  return "enabled" in config ? config.enabled : config.effective.multi_hop_enabled;
}

function ServiceSwitch({ api, cache }: { api: ControlApi; cache: boolean }) {
  const routes = promptCacheCopy();
  const copy = cache ? routes : recallSettingsCopy();
  const [config, setConfig] = useState<RecallConfig | PromptCacheConfig | null>(null);
  const [draft, setDraft] = useState(false);
  const [busy, setBusy] = useState<"load" | "save" | null>("load");
  const [error, setError] = useState<"load" | "save" | null>(null);
  const [saved, setSaved] = useState(false);
  const [review, setReview] = useState(false);
  const latest = useRef(0);
  const transition = useViewTransition();
  const dirty = config !== null && draft !== enabled(config);
  useUnsavedChanges(dirty);
  const canSave = !busy && config !== null && (dirty || config.invalid_stored_value || config.items[0].value === "");

  const advanceRequest = useCallback(() => ++latest.current, []);
  const request = useCallback(async (write?: boolean) => {
    const id = advanceRequest();
    const op = write === undefined ? "load" : "save";
    setReview(false);
    setError(null);
    setSaved(false);
    setBusy(op);
    setConfig(null); // Never allow edits against a stale or unverified response.
    try {
      const result = cache ? await api.promptCacheConfig(write) : write === undefined ? await api.getRecallConfig() : await api.updateRecallConfig(write);
      if (id !== latest.current) return;
      setConfig(result);
      setDraft(enabled(result));
      setSaved(op === "save");
    } catch {
      if (id === latest.current) setError(op);
    } finally {
      if (id === latest.current) setBusy(null);
    }
  }, [advanceRequest, api, cache]);

  useEffect(() => {
    void request();
    return () => { advanceRequest(); }; // Invalidate pending work when this effect ends.
  }, [advanceRequest, request]);

  return <section className="surface">
    <SectionHeading title={copy.title} actions={<Button variant="ghost" size="icon" type="button"
      aria-label={copy.refresh} disabled={busy !== null} onClick={() => void transition(() => request())}>
      <RefreshCw size={16} aria-hidden="true" />
    </Button>} />
    <p id="recall-hop-help" className="form-meta">{copy.help}</p>
    {busy && <LoadingState label={busy === "load" ? copy.loading : copy.saving} compact />}
    {error && <div className="banner error" role="alert">{error === "load" ? copy.loadError : copy.saveError}</div>}
    {saved && <div className="banner neutral" role="status">{copy.saved}</div>}
    {config && <>
      {"enabled" in config && <dl className="form-meta">
        <dt>{routes.decision}</dt><dd>{config.decision_supported ? routes.supported : routes.managed}</dd>
        <dt>{routes.generation}</dt><dd>{config.generation_supported ? routes.supported : routes.managed}</dd>
      </dl>}
      {config.invalid_stored_value ? <div className="banner warning" role="alert">{copy.invalid}</div> :
        <p className="form-meta">{config.items[0].value === "" ? copy.defaultOff :
          enabled(config) ? copy.savedOn : copy.savedOff}</p>}
      <div className="setting-row">
        <Label htmlFor="recall-multi-hop">{copy.title}</Label>
        <Switch id="recall-multi-hop" checked={draft} aria-describedby="recall-hop-help"
          onCheckedChange={(next) => { setDraft(next); setSaved(false); }} />
      </div>
      <div className="drawer-footer"><Button type="button" disabled={!canSave}
        onClick={() => setReview(true)}>{copy.review}</Button></div>
    </>}
    <Dialog open={review} onOpenChange={setReview}><DialogContent className="change-review">
      <DialogHeader><DialogTitle>{copy.review}</DialogTitle>
        <DialogDescription>{draft ? copy.confirmOn : copy.confirmOff}</DialogDescription></DialogHeader>
      <DialogFooter><Button variant="outline" onClick={() => setReview(false)}>{copy.cancel}</Button>
        <Button disabled={!canSave} onClick={() => { if (canSave) void request(draft); }}>{copy.submit}</Button></DialogFooter>
    </DialogContent></Dialog>
  </section>;
}
