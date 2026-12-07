import { useSyncExternalStore } from "react";
import type { Config, GVR, ObjectRef } from "../api/types";

export function gvrKey(g: GVR): string {
  return `${g.group}/${g.version}/${g.resource}`;
}

export function sameGVR(a: GVR, b: GVR): boolean {
  return a.group === b.group && a.version === b.version && a.resource === b.resource;
}

export function refKey(r: ObjectRef): string {
  return `${r.context}|${gvrKey(r.gvr)}|${r.namespace ?? ""}|${r.name}`;
}

const nf = new Intl.NumberFormat("en-US");
export function num(n: number): string {
  return nf.format(n);
}

// humanDuration follows kubectl's duration.HumanDuration.
export function humanDuration(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 120) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 10) return `${m}m${s % 60 ? `${s % 60}s` : ""}`;
  if (m < 180) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 8) return `${h}h${m % 60 ? `${m % 60}m` : ""}`;
  if (h < 48) return `${h}h`;
  const d = Math.floor(h / 24);
  if (h < 24 * 8) return `${d}d${h % 24 ? `${h % 24}h` : ""}`;
  if (h < 24 * 365 * 2) return `${d}d`;
  const y = Math.floor(d / 365);
  if (y < 8) return `${y}y${d % 365 ? `${d % 365}d` : ""}`;
  return `${y}y`;
}

// A shared one-second clock for live ages and counters.
let now = Date.now();
const tickers = new Set<() => void>();
setInterval(() => {
  now = Date.now();
  for (const t of tickers) t();
}, 1000);

export function useNow(): number {
  return useSyncExternalStore(
    (cb) => {
      tickers.add(cb);
      return () => tickers.delete(cb);
    },
    () => now,
  );
}

function globToRe(glob: string): RegExp {
  const esc = glob.replace(/[.+^${}()|[\]\\]/g, "\\$&").replace(/\*/g, ".*").replace(/\?/g, ".");
  return new RegExp(`^${esc}$`);
}

export interface HighlightMatch {
  color: string;
  protected: boolean;
}

// highlightFor applies config highlight rules to a context and namespace.
// An empty namespace matches only whole-cluster rules.
export function highlightFor(cfg: Config | undefined, context: string, namespace: string): HighlightMatch | null {
  for (const r of cfg?.highlight ?? []) {
    if (!globToRe(r.context || "*").test(context)) continue;
    const nss = r.namespaces ?? [];
    if (nss.length === 0 || (namespace && nss.includes(namespace))) return { color: r.color, protected: r.protected };
  }
  return null;
}

// tint returns a translucent version of a CSS colour for row backgrounds.
export function tint(color: string, pct = 18): string {
  return `color-mix(in srgb, ${color} ${pct}%, transparent)`;
}
