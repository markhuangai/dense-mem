import { Button } from "../ui/primitives/button";
import { Input } from "../ui/primitives/input";

type Price = { component: "verifier" | "embedding"; model: string; input_usd_per_million_tokens: number | string; output_usd_per_million_tokens?: number | string };
const encoder = new TextEncoder();
const validRate = (value: unknown) => typeof value === "number" && Number.isFinite(value) && value >= 0 && value <= 1_000_000;

function prices(text: string): Price[] | null {
  if (!text) return [];
  try {
    const parsed: unknown = JSON.parse(text);
    if (!Array.isArray(parsed) || !parsed.every((row) => row && typeof row === "object" && typeof row.model === "string" &&
      (row.component === "embedding" || row.component === "verifier") &&
      Object.keys(row).every((key) => ["model", "component", "input_usd_per_million_tokens", "output_usd_per_million_tokens"].includes(key)))) return null;
    return parsed;
  } catch { return null; }
}

export function priceError(text: string) {
  const rows = prices(text);
  if (!rows) return "Unable to read stored prices. Review the original before replacing it.";
  if (rows.length > 32 || encoder.encode(text).length > 16384) return "Use up to 32 models and 16,384 bytes.";
  const keys = new Set<string>();
  for (const row of rows) {
    if (!row.model || row.model !== row.model.trim() || encoder.encode(row.model).length > 128 || /\p{Cc}/u.test(row.model)) return "Use a model name of 1–128 bytes with no surrounding spaces or control characters.";
    const key = JSON.stringify([row.component, row.model]);
    if (keys.has(key)) return "Each component and model combination must be unique.";
    keys.add(key);
    if (!validRate(row.input_usd_per_million_tokens) || (row.component === "verifier" ? !validRate(row.output_usd_per_million_tokens) : row.output_usd_per_million_tokens !== undefined)) {
      return "Enter rates from 0 to 1,000,000. Only verifiers require an output price.";
    }
  }
  return "";
}

export function priceSummary(text: string) {
  const rows = prices(text);
  if (!rows || priceError(text)) return text;
  return rows.map((row) => `${row.component} · ${row.model} · input ${row.input_usd_per_million_tokens}${row.component === "verifier" ? ` · output ${row.output_usd_per_million_tokens}` : ""}`).join("\n") || "No additional prices";
}

export function ModelPrices({ value, onChange }: { value: string; onChange: (next: string) => void }) {
  const rows = prices(value);
  if (!rows) return <><pre>{value}</pre><Button type="button" variant="outline" onClick={() => onChange("")}>Replace invalid prices</Button></>;
  const change = (next: Price[]) => onChange(next.length ? JSON.stringify(next) : "");
  return <div className="typed-rows"><p>USD per million tokens. A zero rate is free.</p>
    {rows.map((row, i) => {
      const update = (patch: Partial<Price>) => change(rows.map((item, index) => index === i ? { ...item, ...patch } : item));
      function rate(key: "input_usd_per_million_tokens" | "output_usd_per_million_tokens", title: string) {
        return <label>{title}<Input type="number" step="any" min={0} max={1000000} value={row[key] ?? ""}
          onChange={(e) => update({ [key]: e.target.value === "" ? "" : e.target.valueAsNumber })} /></label>;
      }
      return <fieldset key={i}><legend>Model {i + 1}</legend>
        <label>Component<select value={row.component} onChange={(e) => update({ component: e.target.value as Price["component"], output_usd_per_million_tokens: e.target.value === "embedding" ? undefined : "" })}>
          <option value="verifier">Verifier</option><option value="embedding">Embedding</option></select></label>
        <label>Model name<Input value={row.model} onChange={(e) => update({ model: e.target.value })} /></label>
        {rate("input_usd_per_million_tokens", "Input rate")}
        {row.component === "verifier" && rate("output_usd_per_million_tokens", "Output rate")}
        <Button variant="ghost" type="button" onClick={() => change(rows.filter((_, index) => index !== i))}>Remove model {i + 1}</Button>
      </fieldset>;
    })}
    <Button variant="outline" type="button" disabled={rows.length >= 32} onClick={() => change([...rows, { component: "verifier", model: "", input_usd_per_million_tokens: "", output_usd_per_million_tokens: "" }])}>Add model</Button>
  </div>;
}
