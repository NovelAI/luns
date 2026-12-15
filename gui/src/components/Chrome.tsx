// Window chrome: hotbar, sidebar, tab bar, dock, status bar, toasts, and banners.
import { useCallback, useEffect, useRef, useState } from "react";
import * as P from "../api/protocol";
import type { ContextInfo, GVR, PortForwardStatus } from "../api/types";
import { gvrKey, highlightFor, sameGVR, tint } from "../lib/format";
import { buildSidebar, isWorkload, kindLabel, workloadLabel } from "../lib/kinds";
import { client, errText } from "../lib/rpc";
import { bridge, loadResources } from "../lib/session";
import {
  activeTab,
  closeDock,
  closeTab,
  dismissBanner,
  dismissToast,
  focusContext,
  newTab,
  openTab,
  setPinned,
  setState,
  updateTab,
  useStore,
  type DockTab,
  type Tab,
} from "../lib/store";
import { LogTab } from "./LogTab";
import { ContextMenu, MenuItem, MenuSep } from "./Menu";
import { Splitter } from "./ResourceView";
import { TerminalTab } from "./TerminalTab";

const STATE_LABEL: Record<string, string> = {
  Idle: "idle",
  Connecting: "conn",
  AuthWaiting: "auth",
  Ready: "ready",
  Degraded: "degr",
  Failed: "fail",
};

export function StateBadge({ state }: { state: string }) {
  return <span className={`badge badge-${state}`}>{STATE_LABEL[state] ?? state}</span>;
}

export function Hotbar() {
  const contexts = useStore((s) => s.contexts);
  const active = useStore((s) => activeTab(s)?.context);
  const tabs = useStore((s) => s.tabs);
  const openCtx = new Set(tabs.map((t) => t.context));
  const conn = useStore((s) => s.conn);
  return (
    <div className="hotbar" data-testid="hotbar">
      <div className="hotbar-head">
        <span>Contexts</span>
        <button className="btn-small" disabled={conn !== "open"} onClick={() => void client.call(P.MConnectAll).catch(() => {})} title="Connect all contexts">
          connect all
        </button>
      </div>
      <div className="hotbar-list">
        {contexts.map((c: ContextInfo) => (
          <div
            key={c.name}
            className={`hb-item ${active === c.name ? "hb-active" : ""} ${openCtx.has(c.name) ? "hb-open" : ""}`}
            data-testid={`ctx-${c.name}`}
            data-state={c.state}
            title={c.name}
            onClick={() => {
              focusContext(c.name);
              void client.call(P.MConnect, { context: c.name }).catch(() => {});
            }}
          >
            <StateBadge state={c.state} />
            <span className="hb-name">
              {c.short || c.name}
            </span>
          </div>
        ))}
        {contexts.length === 0 && <div className="muted hb-empty">{conn === "open" ? "No contexts in kubeconfig" : "Waiting for backend…"}</div>}
      </div>
    </div>
  );
}

export function Sidebar({ tab }: { tab: Tab | null }) {
  const context = tab?.context ?? "";
  const entry = useStore((s) => (context ? s.resources[context] : undefined));
  const conn = useStore((s) => s.conn);
  const ctx = useStore((s) => s.contexts.find((c) => c.name === context));
  // Custom resource API groups and "Other" start collapsed.
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>({});
  const isCollapsed = (title: string, nested: boolean) => collapsed[title] ?? (nested || title === "Other");
  useEffect(() => {
    if (context && conn === "open" && (ctx?.state === "Ready" || ctx?.state === "Degraded")) loadResources(context);
  }, [context, conn, ctx?.state]);
  if (!tab) return <div className="sidebar" />;
  const go = (gvr: GVR, newTabToo: boolean) => {
    if (newTabToo) openTab({ ...newTab(context, gvr), namespaces: tab.namespaces });
    else if (!sameGVR(gvr, tab.gvr))
      updateTab(tab.id, { gvr, sort: { column: "", desc: false }, search: { ...tab.search, query: "" }, selected: 0, selectedKey: null, scrollTop: 0, detail: null, detailBack: [] });
  };
  const model = entry?.list ? buildSidebar(entry.list) : null;
  const item = (k: { kind: { gvr: GVR; listable: boolean }; label: string }) => (
    <div
      key={gvrKey(k.kind.gvr)}
      className={`sb-item ${sameGVR(k.kind.gvr, tab.gvr) ? "sb-active" : ""} ${k.kind.listable ? "" : "sb-dim"}`}
      onClick={(e) => go(k.kind.gvr, e.metaKey || e.button === 1)}
      data-testid={`sb-${k.kind.gvr.resource}`}
    >
      {k.label}
      {!k.kind.listable && <span className="sb-noaccess">no list access</span>}
    </div>
  );
  const group = (title: string, children: React.ReactNode, nested = false) => {
    const closed = isCollapsed(title, nested);
    return (
      <div key={title} className="sb-group">
        <div className="sb-title" onClick={() => setCollapsed((c) => ({ ...c, [title]: !closed }))}>
          {closed ? "▸" : "▾"} {title}
        </div>
        {!closed && children}
      </div>
    );
  };
  return (
    <div className="sidebar" data-testid="sidebar">
      <div className="sb-context">
        <StateBadge state={ctx?.state ?? "Idle"} />
        <span className="mono sb-ctxname">{context}</span>
      </div>
      {ctx?.serverVersion && <div className="sb-version muted">Kubernetes {ctx.serverVersion}</div>}
      {!model && (
        <div className="sb-loading muted">
          {entry?.error ? `Discovery failed: ${entry.error}` : ctx?.state === "Ready" || ctx?.state === "Degraded" ? "Loading resources…" : `Context is ${ctx?.state ?? "not connected"}`}
        </div>
      )}
      {model && (
        <div className="sb-list">
          {model.groups.map((g) => (g.title ? group(g.title, g.items.map(item)) : g.items.map(item)))}
          {model.custom.length > 0 &&
            group(
              "Custom Resources",
              model.custom.map((c) => group(`${c.group} (${c.items.length})`, <div className="sb-nested">{c.items.map(item)}</div>, true)),
            )}
          {model.other.length > 0 && group("Other", model.other.map(item))}
        </div>
      )}
      {entry?.stale && <div className="sb-stale">Discovery data is cached; revalidating</div>}
    </div>
  );
}

// PinIcon marks a pinned tab where its close button would be.
function PinIcon() {
  return (
    <svg className="tab-pin" viewBox="0 0 16 16" width="11" height="11" aria-hidden="true">
      <path d="M10.5 1.5 14.5 5.5 13 6 10.5 8.5 10 12 8.5 13.5 5.8 10.8 2 14.6 1.4 14 5.2 10.2 2.5 7.5 4 6 7.5 5.5 10 3Z" fill="currentColor" />
    </svg>
  );
}

export function TabBar() {
  const tabs = useStore((s) => s.tabs);
  const activeId = useStore((s) => s.activeTab);
  const contexts = useStore((s) => s.contexts);
  const cfg = useStore((s) => s.config?.config);
  const resources = useStore((s) => s.resources);
  const bar = useRef<HTMLDivElement>(null);
  // The bar has no visible scrollbar, so a vertical wheel scrolls it sideways. The listener is
  // native because React's wheel listener is passive and cannot stop the page from scrolling.
  useEffect(() => {
    const el = bar.current;
    if (!el) return;
    const onWheel = (e: WheelEvent) => {
      if (Math.abs(e.deltaY) <= Math.abs(e.deltaX) || el.scrollWidth <= el.clientWidth) return;
      e.preventDefault();
      el.scrollLeft += e.deltaY;
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
  }, []);
  // Keep the active tab in view when it changes or tabs open, close, or move (pinning reorders them).
  const order = tabs.map((t) => t.id).join(" ");
  useEffect(() => {
    bar.current?.querySelector(".tab-active")?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }, [activeId, order]);
  const [menu, setMenu] = useState<{ x: number; y: number; id: string } | null>(null);
  const closeMenu = useCallback(() => setMenu(null), []);
  const menuTab = menu ? tabs.find((t) => t.id === menu.id) : undefined;
  return (
    <div className="tabbar" ref={bar} data-testid="tabbar">
      {tabs.map((t) => {
        const info = contexts.find((c) => c.name === t.context);
        const st = info?.state ?? "Idle";
        const hl = highlightFor(cfg, t.context, "") ?? t.namespaces.map((n) => highlightFor(cfg, t.context, n)).find(Boolean) ?? null;
        const kind = resources[t.context]?.list?.find((k) => sameGVR(k.gvr, t.gvr))?.kind;
        return (
          <div
            key={t.id}
            className={`tab ${t.id === activeId ? "tab-active" : ""} ${t.pinned ? "tab-pinned" : ""}`}
            style={hl ? { background: tint(hl.color, t.id === activeId ? 34 : 20), boxShadow: `inset 0 -2px 0 ${hl.color}` } : undefined}
            onMouseDown={(e) => {
              if (e.button === 1) closeTab(t.id);
              else if (e.button === 0) setState({ activeTab: t.id, page: "main" });
            }}
            onContextMenu={(e) => {
              e.preventDefault();
              setMenu({ x: e.clientX, y: e.clientY, id: t.id });
            }}
            data-testid="tab"
            data-pinned={t.pinned ? "true" : undefined}
          >
            <span className={`dot dot-${st}`} />
            <span className="tab-ctx" title={t.context}>
              {info?.short || t.context}
            </span>
            <span className="tab-kind">{kindLabel(t.gvr, kind)}</span>
            {t.namespaces.length > 0 && <span className="tab-ns mono">{t.namespaces.join(",")}</span>}
            {t.pinned ? (
              <span className="tab-pin-box" title="Pinned. Right-click to unpin." data-testid="tab-pin">
                <PinIcon />
              </span>
            ) : (
              <button
                className="tab-x"
                onMouseDown={(e) => e.stopPropagation()}
                onClick={(e) => {
                  e.stopPropagation();
                  closeTab(t.id);
                }}
              >
                ×
              </button>
            )}
          </div>
        );
      })}
      <button
        className="tab-new"
        title="New tab (Cmd+T)"
        onClick={() => {
          const cur = tabs.find((t) => t.id === activeId);
          const c = cur?.context ?? contexts[0]?.name;
          if (c) openTab(newTab(c));
        }}
      >
        +
      </button>
      {menu && menuTab && (
        <ContextMenu x={menu.x} y={menu.y} onClose={closeMenu} testId="tab-menu">
          <MenuItem
            testId="tab-pin-toggle"
            onClick={() => {
              setPinned(menuTab.id, !menuTab.pinned);
              closeMenu();
            }}
          >
            {menuTab.pinned ? "Unpin tab" : "Pin tab"}
          </MenuItem>
          <MenuSep />
          <MenuItem
            testId="tab-close"
            disabled={menuTab.pinned}
            onClick={() => {
              closeTab(menuTab.id);
              closeMenu();
            }}
          >
            Close tab<span className="menu-key">{menuTab.pinned ? "unpin first" : "Cmd+W"}</span>
          </MenuItem>
        </ContextMenu>
      )}
    </div>
  );
}

// The dock leaves the tab bar and at least this much of the resource view visible.
const MIN_CONTENT = 160;

// maxDockHeight is the tallest dock that keeps MIN_CONTENT pixels for the resource view.
function maxDockHeight(): number {
  const center = document.querySelector(".center")?.getBoundingClientRect().height ?? 1200;
  const bar = document.querySelector(".tabbar")?.getBoundingClientRect().height ?? 28;
  return Math.max(120, center - bar - MIN_CONTENT);
}

// dockTarget names what a dock tab shows: pod and container, or a workload such as deploy/web.
function dockTarget(t: DockTab): string {
  return isWorkload(t.ref.gvr) ? workloadLabel(t.ref.gvr, t.ref.name) : `${t.ref.name}/${t.container}`;
}

export function Dock() {
  const tabs = useStore((s) => s.dockTabs);
  const active = useStore((s) => s.activeDock);
  const open = useStore((s) => s.dockOpen);
  const height = useStore((s) => s.dockHeight);
  const contexts = useStore((s) => s.contexts);
  // Keep the active tab in view when the strip scrolls.
  useEffect(() => {
    document.querySelector(".dock-tab-active")?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }, [active, tabs.length]);
  if (tabs.length === 0) return null;
  return (
    <div className="dock" style={{ height: open ? height : undefined }} data-testid="dock">
      {open && <Splitter vertical onDrag={(dy) => setState((s) => ({ dockHeight: Math.max(120, Math.min(maxDockHeight(), s.dockHeight - dy)) }))} />}
      <div className="dock-tabs">
        <div className="dock-tabs-scroll" data-testid="dock-tabs">
          {tabs.map((t) => (
            <div
              key={t.id}
              className={`dock-tab ${t.id === active ? "dock-tab-active" : ""}`}
              onClick={() => setState({ activeDock: t.id, dockOpen: true })}
              title={`${t.type === "log" ? "Logs" : "Shell"} ${t.ref.namespace ?? ""}/${dockTarget(t)} in ${t.ref.context}`}
              data-testid="dock-tab"
            >
              <span className="dock-type">{t.type === "log" ? "Logs" : "Shell"}</span>
              <span className="mono">{dockTarget(t)}</span>
              <span className="muted dock-ctx">{contexts.find((c) => c.name === t.ref.context)?.short || t.ref.context}</span>
              <button
                className="tab-x"
                onClick={(e) => {
                  e.stopPropagation();
                  closeDock(t.id);
                }}
              >
                ×
              </button>
            </div>
          ))}
        </div>
        <button className="btn-small" onClick={() => setState((s) => ({ dockOpen: !s.dockOpen }))}>
          {open ? "minimize" : "restore"}
        </button>
      </div>
      <div className="dock-body" style={{ display: open ? "flex" : "none" }}>
        {tabs.map((t) => (t.type === "log" ? <LogTab key={t.id} tab={t} active={t.id === active} /> : <TerminalTab key={t.id} tab={t} active={t.id === active} />))}
      </div>
    </div>
  );
}

const PF_CLASS: Record<string, string> = { Starting: "pending", Active: "ok", Reconnecting: "warn", Failed: "error", Stopped: "done" };

export function PortForwardList() {
  const pfs = Object.values(useStore((s) => s.portForwards));
  return (
    <div className="popover pfpop" data-testid="pf-list">
      <div className="pf-head">
        <b>Port-forwards</b>
        <span className="spacer" />
        <button className="btn-small" onClick={() => setState({ pfOpen: false })}>
          close
        </button>
      </div>
      {pfs.length === 0 && <div className="muted">No active port-forwards. Start one from a pod or service detail panel.</div>}
      {pfs.map((pf: PortForwardStatus) => (
        <div key={pf.id} className="pf-row">
          <span className={`st-${PF_CLASS[pf.state] ?? "neutral"} pf-state`}>{pf.state}</span>
          {pf.localPort > 0 ? (
            <a className="link mono" onClick={() => void bridge.openExternal(`http://127.0.0.1:${pf.localPort}`)}>
              127.0.0.1:{pf.localPort}
            </a>
          ) : (
            <span className="muted mono">port pending</span>
          )}
          <span className="mono">
            → {pf.spec.target.gvr.resource}/{pf.spec.target.namespace}/{pf.spec.target.name}:{pf.spec.remotePort}
          </span>
          <span className="muted">{pf.spec.target.context}</span>
          {pf.pod && <span className="muted mono">pod {pf.pod}</span>}
          {pf.error && <span className="st-error">{pf.error.message}</span>}
          <span className="spacer" />
          <button className="btn-small" onClick={() => void client.call(P.MStopPortForward, { id: pf.id }).catch((e) => alert(errText(e)))}>
            Stop
          </button>
        </div>
      ))}
    </div>
  );
}

export function StatusBar() {
  const conn = useStore((s) => s.conn);
  const sidecar = useStore((s) => s.sidecar);
  const version = useStore((s) => s.version);
  const pfCount = useStore((s) => Object.keys(s.portForwards).length);
  const pfOpen = useStore((s) => s.pfOpen);
  const safe = useStore((s) => s.init?.safeMode);
  const tab = useStore((s) => activeTab(s));
  const ctx = useStore((s) => s.contexts.find((c) => c.name === tab?.context));
  const dockCount = useStore((s) => s.dockTabs.length);
  const backend =
    conn === "open" ? "backend connected" : sidecar.phase === "exited" ? `backend exited: ${sidecar.message ?? ""}` : sidecar.phase === "starting" ? "starting backend…" : "connecting to backend…";
  return (
    <div className="statusbar">
      <span className={`sb-conn conn-${conn}`}>{backend}</span>
      {version && <span className="muted">sidecar {version}</span>}
      {safe && <span className="tag-warn">SAFE MODE</span>}
      {ctx && (
        <span>
          {ctx.name}: <span className={`st-text-${ctx.state}`}>{ctx.state}</span>
          {ctx.serverVersion ? ` · ${ctx.serverVersion}` : ""}
        </span>
      )}
      <span className="spacer" />
      {dockCount > 0 && (
        <button className="sbtn" onClick={() => setState((s) => ({ dockOpen: !s.dockOpen }))}>
          Dock ({dockCount})
        </button>
      )}
      <button className={`sbtn ${pfOpen ? "sbtn-on" : ""}`} onClick={() => setState((s) => ({ pfOpen: !s.pfOpen }))} data-testid="pf-button">
        Port-forwards: {pfCount}
      </button>
      <button className="sbtn" onClick={() => setState((s) => ({ page: s.page === "settings" ? "main" : "settings" }))} data-testid="settings-button">
        Settings
      </button>
    </div>
  );
}

export function Toasts() {
  const toasts = useStore((s) => s.toasts);
  return (
    <div className="toasts">
      {toasts.map((t) => (
        <div key={t.id} className={`toast toast-${t.level}`} onClick={() => dismissToast(t.id)} data-testid="toast">
          <div>{t.message}</div>
          {t.detail && <pre>{t.detail}</pre>}
        </div>
      ))}
    </div>
  );
}

export function Banners() {
  const banners = useStore((s) => s.banners);
  const cfgErr = useStore((s) => s.config?.error);
  const cfgPath = useStore((s) => s.config?.path);
  return (
    <>
      {cfgErr && (
        <div className="banner banner-error" data-testid="config-error">
          Config file {cfgPath} has an error; the last valid config is in use: {cfgErr.message}
          {cfgErr.detail && <pre>{cfgErr.detail}</pre>}
        </div>
      )}
      {banners.map((b) => (
        <div key={b.id} className={`banner banner-${b.level}`} data-testid={`banner-${b.id}`}>
          <span className="spacer">
            {b.message}
            {b.detail && <pre>{b.detail}</pre>}
          </span>
          <button className="btn-small" onClick={() => dismissBanner(b.id)}>
            dismiss
          </button>
        </div>
      ))}
    </>
  );
}
