// Connects the store to the Electron bridge and the sidecar socket.
import type { HelloResult } from "../api/protocol";
import * as P from "../api/protocol";
import type { ContextInfo, PortForwardStatus, ResourceKind } from "../api/types";
import type { LunsBridge, RendererState } from "./bridge";
import { client, errText } from "./rpc";
import { addBanner, getState, pinnedFirst, savedTab, setState, subscribe, tabFromSaved, toast } from "./store";

declare global {
  interface Window {
    luns: LunsBridge;
  }
}

export const bridge: LunsBridge = window.luns;

let healthyTimer: ReturnType<typeof setTimeout> | null = null;

export async function startSession(): Promise<void> {
  // Listeners go first so a sidecar event between init() and registration is not lost.
  wireEvents();
  client.onStatus(() => {
    setState({ conn: client.status, gen: client.gen });
    if (client.status === "open") void onOpen();
  });
  bridge.onSidecar((ev) => {
    const prev = getState().sidecar;
    setState({ sidecar: ev });
    if (ev.phase === "running" && ev.port) {
      if (ev.restarted && prev.phase !== "running") toast("warn", "Backend restarted. Views were reopened.");
      client.setPort(ev.port);
    } else if (ev.phase === "exited") {
      client.setPort(null);
      toast("warn", "Backend exited unexpectedly", ev.message);
    }
  });
  bridge.onZoom((zoom) => setState({ zoom }));
  const info = await bridge.init();
  const st = info.state;
  const saved = st?.tabs.map(tabFromSaved) ?? [];
  // The active index refers to the file's order, so it is resolved before pinned tabs move first.
  const active = saved[st?.activeTab ?? 0]?.id ?? null;
  setState({
    init: info,
    tabs: pinnedFirst(saved),
    activeTab: active,
    columnWidths: st?.columnWidths ?? {},
    columnLayout: st?.columnLayout ?? {},
    zoom: info.zoom,
    dockHeight: st?.dockHeight ?? 300,
    detailWidth: st?.detailWidth ?? 640,
  });
  if (info.safeMode) {
    addBanner({
      id: "safe-mode",
      level: "warn",
      message: `Safe mode: the last ${info.failures} startups did not complete, so saved tabs and layout were not loaded.`,
    });
  }
  if (info.stateNotice) addBanner({ id: "state-notice", level: "warn", message: info.stateNotice });

  if (info.port && getState().sidecar.phase !== "running") {
    setState({ sidecar: { phase: "running", port: info.port, restarted: false } });
    client.setPort(info.port);
  }
  persistState();
}

async function onOpen(): Promise<void> {
  try {
    const h = await client.call<HelloResult>(P.MHello);
    const pfs: Record<string, PortForwardStatus> = {};
    for (const pf of h.portForwards ?? []) pfs[pf.id] = pf;
    setState({ version: h.version, contexts: h.contexts ?? [], config: h.config, portForwards: pfs, resources: {} });
    if (h.shellEnvError) {
      addBanner({ id: "shell-env", level: "warn", message: "Loading the login shell environment failed. Exec plugins may not be found.", detail: h.shellEnvError });
    }
    // Connect contexts that have open tabs.
    const wanted = new Set(getState().tabs.map((t) => t.context));
    for (const c of wanted) void client.call(P.MConnect, { context: c }).catch(() => {});
    if (!healthyTimer) {
      healthyTimer = setTimeout(() => {
        if (client.status === "open") bridge.healthy();
        else healthyTimer = null;
      }, 10_000);
    }
  } catch (e) {
    toast("error", "hello failed", errText(e));
  }
}

function upsertContext(list: ContextInfo[], c: ContextInfo): ContextInfo[] {
  const i = list.findIndex((x) => x.name === c.name);
  if (i < 0) return [...list, c];
  const out = list.slice();
  out[i] = c;
  return out;
}

function wireEvents(): void {
  client.on("contexts", (ev) => setState({ contexts: ev.contexts ?? [] }));
  client.on("context", (ev) => ev.context && setState((s) => ({ contexts: upsertContext(s.contexts, ev.context!) })));
  client.on("config", (ev) => ev.config && setState({ config: ev.config }));
  client.on("resources", (ev) => {
    const r = ev.resources;
    if (r) setState((s) => ({ resources: { ...s.resources, [r.context]: { list: r.resources ?? [], stale: r.stale } } }));
  });
  client.on("portForward", (ev) => {
    const pf = ev.portForward;
    if (!pf) return;
    setState((s) => {
      const m = { ...s.portForwards };
      if (pf.state === "Stopped") delete m[pf.id];
      else m[pf.id] = pf;
      return { portForwards: m };
    });
  });
  client.on("notice", (ev) => {
    const n = ev.notice;
    if (n) toast(n.level === "error" ? "error" : n.level === "warn" ? "warn" : "info", n.message, n.detail);
  });
}

const inflightResources = new Set<string>();

// loadResources fetches discovery for a context once per connection.
export function loadResources(context: string): void {
  const s = getState();
  if (s.conn !== "open" || s.resources[context]?.list || inflightResources.has(context)) return;
  inflightResources.add(context);
  client
    .call<ResourceKind[]>(P.MResources, { context })
    .then((list) => setState((st) => ({ resources: { ...st.resources, [context]: { list: list ?? [] } } })))
    .catch((e) => setState((st) => ({ resources: { ...st.resources, [context]: { list: null, error: errText(e) } } })))
    .finally(() => inflightResources.delete(context));
}

// persistState sends the renderer part of the saved state to main when it changes.
function persistState(): void {
  let last = "";
  let timer: ReturnType<typeof setTimeout> | null = null;
  subscribe(() => {
    if (timer) return;
    timer = setTimeout(() => {
      timer = null;
      const s = getState();
      const rs: RendererState = {
        tabs: s.tabs.map(savedTab),
        activeTab: Math.max(0, s.tabs.findIndex((t) => t.id === s.activeTab)),
        columnWidths: s.columnWidths,
        columnLayout: s.columnLayout,
        dockHeight: s.dockHeight,
        detailWidth: s.detailWidth,
      };
      const j = JSON.stringify(rs);
      if (j !== last) {
        last = j;
        bridge.saveState(rs);
      }
    }, 400);
  });
}

export async function copyDiagnostics(): Promise<void> {
  let text: string | null = null;
  try {
    text = await client.call<string>(P.MDiagnostics, undefined, 3000);
  } catch (e) {
    text = `(sidecar diagnostics failed: ${errText(e)})`;
  }
  const s = getState();
  const extra = [
    "",
    "== renderer ==",
    `socket: ${s.conn}, sidecar version ${s.version || "unknown"}`,
    `tabs: ${s.tabs.map((t) => `${t.context}:${t.gvr.resource}${t.pinned ? " (pinned)" : ""}`).join(", ") || "none"}`,
  ].join("\n");
  await bridge.copyDiagnostics((text ?? "") + "\n" + extra);
  toast("info", "Diagnostics copied to the clipboard");
}
