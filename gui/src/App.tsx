import { useEffect } from "react";
import { createFromYaml } from "./lib/actions";
import { gvrKey } from "./lib/format";
import { copyDiagnostics, bridge } from "./lib/session";
import { activeTab, closeTab, getState, newTab, openTab, setState, toast, updateTab, useStore } from "./lib/store";
import { Banners, Dock, Hotbar, PortForwardList, Sidebar, StatusBar, TabBar, Toasts } from "./components/Chrome";
import { DialogHost } from "./components/Dialogs";
import { ResourceView } from "./components/ResourceView";
import { Settings } from "./components/Settings";

function onEscape(e: KeyboardEvent) {
  if (e.key !== "Escape") return;
  const s = getState();
  const top = s.dialogs[s.dialogs.length - 1];
  if (top) {
    top.cancel();
    return;
  }
  const t = e.target as HTMLElement | null;
  if (t?.closest(".xterm, .monaco-editor")) return;
  if (s.pfOpen) setState({ pfOpen: false });
  else if (s.page === "settings") setState({ page: "main" });
  else {
    const tab = activeTab(s);
    if (tab?.detail) updateTab(tab.id, { detail: null, detailBack: [] });
  }
}

export function App() {
  const tab = useStore((s) => activeTab(s));
  const page = useStore((s) => s.page);
  const pfOpen = useStore((s) => s.pfOpen);
  const hasContexts = useStore((s) => s.contexts.length > 0);
  const conn = useStore((s) => s.conn);

  useEffect(() => {
    window.addEventListener("keydown", onEscape);
    const off = bridge.onMenu((a) => {
      const s = getState();
      const cur = activeTab(s);
      if (a === "new-tab") {
        const c = cur?.context ?? s.contexts[0]?.name;
        if (c) openTab(newTab(c));
      } else if (a === "close-tab") {
        if (cur?.pinned) toast("info", "Pinned tabs stay open. Right-click the tab to unpin it.");
        else if (cur) closeTab(cur.id);
      } else if (a === "create") void createFromYaml();
      else if (a === "settings") setState({ page: "settings" });
      else if (a === "port-forwards") setState({ pfOpen: true });
      else if (a === "copy-diagnostics") void copyDiagnostics();
    });
    return () => {
      window.removeEventListener("keydown", onEscape);
      off();
    };
  }, []);

  return (
    <div className="app">
      <Hotbar />
      <Sidebar tab={tab} />
      <div className="center">
        <TabBar />
        <Banners />
        <div className="content">
          {page === "settings" ? (
            <Settings />
          ) : tab ? (
            <ResourceView key={`${tab.id}|${tab.context}|${gvrKey(tab.gvr)}`} tab={tab} />
          ) : (
            <div className="welcome">
              <h1>luns</h1>
              <p>{hasContexts ? "Pick a context on the left to open its Pods." : conn === "open" ? "The kubeconfig has no contexts." : "Waiting for the backend…"}</p>
              <p className="muted">Cmd+T new tab · Cmd+W close tab · / search · j/k move · Enter details · Esc close</p>
            </div>
          )}
        </div>
        <Dock />
      </div>
      <StatusBar />
      {pfOpen && <PortForwardList />}
      <Toasts />
      <DialogHost />
    </div>
  );
}
