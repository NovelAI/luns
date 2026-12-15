// Application state. A single immutable object with subscribe/select, no library.
import { useSyncExternalStore, type ReactNode } from "react";
import type {
  Column,
  ConfigStatus,
  ContextInfo,
  GVR,
  ObjectRef,
  PortForwardStatus,
  ResourceKind,
  Row,
  SearchSpec,
  SortSpec,
} from "../api/types";
import type { ColumnLayout, InitInfo, SavedTab, SidecarEvent } from "./bridge";
import type { ConnStatus } from "./rpc";
import { PODS } from "./kinds";

export interface DetailTarget {
  ref: ObjectRef;
  // The table row the detail was opened from, for container states and for the fields shown
  // until the full object arrives, with the columns of its view.
  row?: Row;
  columns?: Column[];
}

export interface Tab {
  id: string;
  context: string;
  gvr: GVR;
  namespaces: string[];
  search: SearchSpec;
  // sort is what the tab asks core for; an empty column selects the kind's default.
  sort: SortSpec;
  selected: number;
  selectedKey: string | null;
  scrollTop: number;
  detail: DetailTarget | null;
  // Details visited before the current one through links inside the detail panel.
  detailBack: DetailTarget[];
  // A pinned tab sits before the unpinned ones, cannot be closed until unpinned, and keeps its
  // selection and detail across launches.
  pinned: boolean;
}

export interface DockTab {
  id: string;
  type: "log" | "exec";
  ref: ObjectRef;
  container: string;
}

export interface Toast {
  id: number;
  level: "info" | "warn" | "error";
  message: string;
  detail?: string;
}

export interface Banner {
  id: string;
  level: "info" | "warn" | "error";
  message: string;
  detail?: string;
}

export interface Dialog {
  id: number;
  render: () => ReactNode;
  cancel: () => void;
}

export interface ResourcesEntry {
  list: ResourceKind[] | null;
  error?: string;
  stale?: boolean;
}

export interface AppState {
  init: InitInfo | null;
  conn: ConnStatus;
  gen: number;
  sidecar: SidecarEvent;
  version: string;
  contexts: ContextInfo[];
  resources: Record<string, ResourcesEntry>;
  config: ConfigStatus | null;
  portForwards: Record<string, PortForwardStatus>;
  toasts: Toast[];
  banners: Banner[];
  tabs: Tab[];
  activeTab: string | null;
  columnWidths: Record<string, Record<string, number>>;
  columnLayout: Record<string, ColumnLayout>;
  zoom: number;
  dockTabs: DockTab[];
  activeDock: string | null;
  dockOpen: boolean;
  dockHeight: number;
  detailWidth: number;
  dialogs: Dialog[];
  page: "main" | "settings";
  pfOpen: boolean;
}

let state: AppState = {
  init: null,
  conn: "down",
  gen: 0,
  sidecar: { phase: "starting", port: null, restarted: false },
  version: "",
  contexts: [],
  resources: {},
  config: null,
  portForwards: {},
  toasts: [],
  banners: [],
  tabs: [],
  activeTab: null,
  columnWidths: {},
  columnLayout: {},
  zoom: 1,
  dockTabs: [],
  activeDock: null,
  dockOpen: false,
  dockHeight: 300,
  detailWidth: 640,
  dialogs: [],
  page: "main",
  pfOpen: false,
};

const subs = new Set<() => void>();

export function getState(): AppState {
  return state;
}

export function setState(patch: Partial<AppState> | ((s: AppState) => Partial<AppState>)): void {
  const p = typeof patch === "function" ? patch(state) : patch;
  state = { ...state, ...p };
  for (const s of subs) s();
}

export function subscribe(fn: () => void): () => void {
  subs.add(fn);
  return () => subs.delete(fn);
}

export function useStore<T>(sel: (s: AppState) => T): T {
  return useSyncExternalStore(subscribe, () => sel(state));
}

let idSeq = 0;
export function newId(prefix: string): string {
  return `${prefix}${++idSeq}`;
}

// ---- tabs ----

export function tabFromSaved(t: SavedTab): Tab {
  return {
    id: newId("t"),
    context: t.context,
    gvr: t.gvr,
    namespaces: t.namespaces,
    search: t.search,
    sort: t.sort,
    selected: t.selected ?? 0,
    selectedKey: t.selectedKey ?? null,
    scrollTop: t.scrollTop ?? 0,
    detail: t.detail ? { ref: t.detail } : null,
    detailBack: [],
    pinned: t.pinned === true,
  };
}

export function savedTab(t: Tab): SavedTab {
  const base: SavedTab = { context: t.context, gvr: t.gvr, namespaces: t.namespaces, search: t.search, sort: { column: t.sort.column, desc: t.sort.desc } };
  if (!t.pinned) return base;
  return {
    ...base,
    pinned: true,
    ...(t.selectedKey !== null ? { selectedKey: t.selectedKey, selected: t.selected } : {}),
    scrollTop: Math.round(t.scrollTop),
    ...(t.detail ? { detail: t.detail.ref } : {}),
  };
}

// pinnedFirst moves pinned tabs before the others and keeps the order within each group.
export function pinnedFirst(tabs: Tab[]): Tab[] {
  return [...tabs.filter((t) => t.pinned), ...tabs.filter((t) => !t.pinned)];
}

export function newTab(context: string, gvr: GVR = PODS): Tab {
  return {
    id: newId("t"),
    context,
    gvr,
    namespaces: [],
    search: { query: "", caseSensitive: false, regex: false },
    sort: { column: "", desc: false },
    selected: 0,
    selectedKey: null,
    scrollTop: 0,
    detail: null,
    detailBack: [],
    pinned: false,
  };
}

export function activeTab(s: AppState = state): Tab | null {
  return s.tabs.find((t) => t.id === s.activeTab) ?? null;
}

export function updateTab(id: string, patch: Partial<Tab> | ((t: Tab) => Partial<Tab>)): void {
  setState((s) => ({
    tabs: s.tabs.map((t) => (t.id === id ? { ...t, ...(typeof patch === "function" ? patch(t) : patch) } : t)),
  }));
}

export function openTab(t: Tab): void {
  setState((s) => ({ tabs: [...s.tabs, t], activeTab: t.id, page: "main" }));
}

// setPinned pins a tab to the end of the pinned group, or unpins it to the start of the rest,
// so the tab moves as little as possible.
export function setPinned(id: string, pinned: boolean): void {
  setState((s) => {
    const t = s.tabs.find((x) => x.id === id);
    if (!t || t.pinned === pinned) return {};
    const rest = s.tabs.filter((x) => x.id !== id);
    const at = rest.filter((x) => x.pinned).length;
    return { tabs: [...rest.slice(0, at), { ...t, pinned }, ...rest.slice(at)] };
  });
}

// closeTab ignores a pinned tab, so a stray Cmd+W or middle click cannot drop it.
export function closeTab(id: string): void {
  setState((s) => {
    const i = s.tabs.findIndex((t) => t.id === id);
    if (i < 0 || s.tabs[i].pinned) return {};
    const tabs = s.tabs.filter((t) => t.id !== id);
    let active = s.activeTab;
    if (active === id) active = tabs[Math.min(i, tabs.length - 1)]?.id ?? null;
    return { tabs, activeTab: active };
  });
}

// focusContext focuses a tab of a context, or opens one on Pods.
export function focusContext(context: string): void {
  const s = state;
  const cur = activeTab(s);
  if (cur?.context === context) {
    setState({ page: "main" });
    return;
  }
  const t = s.tabs.find((x) => x.context === context);
  if (t) setState({ activeTab: t.id, page: "main" });
  else openTab(newTab(context));
}

// ---- toasts and banners ----

let toastSeq = 0;
export function toast(level: Toast["level"], message: string, detail?: string): void {
  const id = ++toastSeq;
  setState((s) => ({ toasts: [...s.toasts.slice(-5), { id, level, message, detail }] }));
  if (level !== "error") setTimeout(() => dismissToast(id), level === "warn" ? 10000 : 5000);
}

export function dismissToast(id: number): void {
  setState((s) => ({ toasts: s.toasts.filter((t) => t.id !== id) }));
}

export function addBanner(b: Banner): void {
  setState((s) => ({ banners: [...s.banners.filter((x) => x.id !== b.id), b] }));
}

export function dismissBanner(id: string): void {
  setState((s) => ({ banners: s.banners.filter((b) => b.id !== id) }));
}

// ---- dialogs ----

let dialogSeq = 0;

// openDialog shows a modal. The renderer calls done(value); Escape or a backdrop click resolves cancelValue.
export function openDialog<T>(render: (done: (v: T) => void) => ReactNode, cancelValue: T): Promise<T> {
  return new Promise((resolve) => {
    const id = ++dialogSeq;
    let settled = false;
    const done = (v: T) => {
      if (settled) return;
      settled = true;
      setState((s) => ({ dialogs: s.dialogs.filter((d) => d.id !== id) }));
      resolve(v);
    };
    setState((s) => ({ dialogs: [...s.dialogs, { id, render: () => render(done), cancel: () => done(cancelValue) }] }));
  });
}

// ---- dock ----

export function openDock(t: Omit<DockTab, "id">): void {
  const tab = { ...t, id: newId("d") };
  setState((s) => ({ dockTabs: [...s.dockTabs, tab], activeDock: tab.id, dockOpen: true }));
}

export function closeDock(id: string): void {
  setState((s) => {
    const i = s.dockTabs.findIndex((t) => t.id === id);
    const tabs = s.dockTabs.filter((t) => t.id !== id);
    let active = s.activeDock;
    if (active === id) active = tabs[Math.min(i, tabs.length - 1)]?.id ?? null;
    return { dockTabs: tabs, activeDock: active, dockOpen: tabs.length > 0 && s.dockOpen };
  });
}
