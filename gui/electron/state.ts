import fs from "node:fs";
import path from "node:path";
import type { ObjectRef } from "../src/api/types";
import { COMPATIBLE_STATE_VERSIONS, STATE_VERSION, type Bounds, type ColumnLayout, type RendererState, type SavedState, type SavedTab } from "../src/lib/bridge";

// writeAtomic writes through a temporary file and a rename, so a crash cannot leave a partial file.
export function writeAtomic(file: string, data: string): void {
  const tmp = `${file}.${process.pid}.tmp`;
  fs.writeFileSync(tmp, data);
  fs.renameSync(tmp, file);
}

function isObj(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function validTab(t: unknown): t is SavedTab {
  if (!isObj(t) || typeof t.context !== "string" || !isObj(t.gvr)) return false;
  const g = t.gvr;
  return typeof g.group === "string" && typeof g.version === "string" && typeof g.resource === "string";
}

function validRef(r: unknown): r is ObjectRef {
  if (!isObj(r) || typeof r.context !== "string" || typeof r.name !== "string" || !isObj(r.gvr)) return false;
  const g = r.gvr;
  return typeof g.group === "string" && typeof g.version === "string" && typeof g.resource === "string" && (r.namespace === undefined || typeof r.namespace === "string");
}

const count = (v: unknown): number | undefined => (typeof v === "number" && Number.isFinite(v) && v >= 0 ? Math.floor(v) : undefined);

// pinnedFields keeps the view position of a pinned tab. Anything malformed is dropped on its own,
// so a bad selection never costs the user the tab.
function pinnedFields(t: SavedTab): Partial<SavedTab> {
  if (t.pinned !== true) return {};
  const out: Partial<SavedTab> = { pinned: true };
  if (typeof t.selectedKey === "string") {
    out.selectedKey = t.selectedKey;
    out.selected = count(t.selected) ?? 0;
  }
  const top = count(t.scrollTop);
  if (top !== undefined) out.scrollTop = top;
  if (validRef(t.detail)) {
    const d = t.detail;
    out.detail = { context: d.context, gvr: { group: d.gvr.group, version: d.gvr.version, resource: d.gvr.resource }, name: d.name, ...(d.namespace !== undefined ? { namespace: d.namespace } : {}) };
  }
  return out;
}

function cleanTab(t: SavedTab): SavedTab {
  const s: Record<string, unknown> = isObj(t.search) ? t.search : {};
  const o: Record<string, unknown> = isObj(t.sort) ? t.sort : {};
  return {
    ...pinnedFields(t),
    context: t.context,
    gvr: { group: t.gvr.group, version: t.gvr.version, resource: t.gvr.resource },
    namespaces: Array.isArray(t.namespaces) ? t.namespaces.filter((n) => typeof n === "string") : [],
    search: {
      query: typeof s.query === "string" ? s.query : "",
      caseSensitive: s.caseSensitive === true,
      regex: s.regex === true,
    },
    sort: { column: typeof o.column === "string" ? o.column : "", desc: o.desc === true },
  };
}

const strings = (v: unknown): string[] => (Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : []);

function cleanLayouts(v: unknown): Record<string, ColumnLayout> {
  const out: Record<string, ColumnLayout> = {};
  if (!isObj(v)) return out;
  for (const [k, l] of Object.entries(v)) {
    if (isObj(l)) out[k] = { order: strings(l.order), hidden: strings(l.hidden).filter((c) => c !== "Name") };
  }
  return out;
}

// validZoom accepts the factors Chromium supports comfortably.
export function validZoom(z: unknown): number | undefined {
  return typeof z === "number" && Number.isFinite(z) && z >= 0.25 && z <= 5 ? z : undefined;
}

function validBounds(b: unknown): b is Bounds {
  return isObj(b) && ["x", "y", "width", "height"].every((k) => typeof b[k] === "number" && Number.isFinite(b[k]));
}

export interface LoadResult {
  state: SavedState | null;
  notice?: string;
}

// StateStore holds the versioned UI state file. An unknown version or a parse
// failure discards the file and reports a notice.
export class StateStore {
  readonly file: string;
  private current: SavedState;
  private timer: NodeJS.Timeout | null = null;

  constructor(dir: string) {
    this.file = path.join(dir, "state.json");
    this.current = { version: STATE_VERSION, tabs: [], activeTab: 0, columnWidths: {}, columnLayout: {} };
  }

  load(): LoadResult {
    let raw: string;
    try {
      raw = fs.readFileSync(this.file, "utf8");
    } catch {
      return { state: null };
    }
    const discard = (why: string): LoadResult => {
      try {
        fs.renameSync(this.file, `${this.file}.discarded-${Date.now()}`);
      } catch {
        // Ignore: the next save overwrites it.
      }
      return { state: null, notice: `Saved UI state was discarded: ${why}` };
    };
    let parsed: unknown;
    try {
      parsed = JSON.parse(raw);
    } catch (e) {
      return discard(`parse error: ${(e as Error).message}`);
    }
    if (!isObj(parsed)) return discard("not a JSON object");
    if (!COMPATIBLE_STATE_VERSIONS.includes(parsed.version as number)) return discard(`unknown version ${JSON.stringify(parsed.version)}`);
    const tabs = Array.isArray(parsed.tabs) ? parsed.tabs.filter(validTab).map(cleanTab) : [];
    const widths: SavedState["columnWidths"] = {};
    if (isObj(parsed.columnWidths)) {
      for (const [k, v] of Object.entries(parsed.columnWidths)) {
        if (!isObj(v)) continue;
        const m: Record<string, number> = {};
        for (const [c, w] of Object.entries(v)) if (typeof w === "number" && w > 10 && w < 4000) m[c] = w;
        widths[k] = m;
      }
    }
    const st: SavedState = {
      version: STATE_VERSION,
      tabs,
      activeTab: typeof parsed.activeTab === "number" ? Math.max(0, Math.min(tabs.length - 1, parsed.activeTab)) : 0,
      columnWidths: widths,
      columnLayout: cleanLayouts(parsed.columnLayout),
      bounds: validBounds(parsed.bounds) ? parsed.bounds : undefined,
      dockHeight: typeof parsed.dockHeight === "number" ? parsed.dockHeight : undefined,
      detailWidth: typeof parsed.detailWidth === "number" ? parsed.detailWidth : undefined,
      zoom: validZoom(parsed.zoom),
    };
    this.current = st;
    return { state: st };
  }

  get bounds(): Bounds | undefined {
    return this.current.bounds;
  }

  setRenderer(s: RendererState): void {
    this.current = { ...this.current, ...s, version: STATE_VERSION };
    this.schedule();
  }

  setZoom(z: number): void {
    this.current = { ...this.current, zoom: z };
    this.schedule();
  }

  setBounds(b: Bounds): void {
    this.current = { ...this.current, bounds: b };
    this.schedule();
  }

  private schedule(): void {
    if (this.timer) return;
    this.timer = setTimeout(() => this.flush(), 500);
  }

  flush(): void {
    if (this.timer) clearTimeout(this.timer);
    this.timer = null;
    try {
      writeAtomic(this.file, JSON.stringify(this.current, null, 1));
    } catch {
      // A failed save keeps the previous file.
    }
  }
}

// StartupCounter counts consecutive startups that did not reach a healthy renderer.
export class StartupCounter {
  readonly file: string;
  readonly previousFailures: number;

  constructor(dir: string) {
    this.file = path.join(dir, "startup.json");
    let n = 0;
    try {
      const v = JSON.parse(fs.readFileSync(this.file, "utf8"));
      if (typeof v.consecutiveFailures === "number") n = v.consecutiveFailures;
    } catch {
      n = 0;
    }
    this.previousFailures = n;
    this.write(n + 1);
  }

  private write(n: number): void {
    try {
      writeAtomic(this.file, JSON.stringify({ consecutiveFailures: n }));
    } catch {
      // Ignore: safe mode is best effort.
    }
  }

  healthy(): void {
    this.write(0);
  }
}
