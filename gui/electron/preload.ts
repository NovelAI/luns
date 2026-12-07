import { contextBridge, ipcRenderer } from "electron";
import type { LunsBridge, MenuAction, RendererState, SidecarEvent } from "../src/lib/bridge";

// The renderer receives only the sidecar port, never the token.
const bridge: LunsBridge = {
  init: () => ipcRenderer.invoke("luns:init"),
  onSidecar(cb) {
    const h = (_e: unknown, ev: SidecarEvent) => cb(ev);
    ipcRenderer.on("luns:sidecar", h);
    return () => ipcRenderer.removeListener("luns:sidecar", h);
  },
  onMenu(cb) {
    const h = (_e: unknown, a: MenuAction) => cb(a);
    ipcRenderer.on("luns:menu", h);
    return () => ipcRenderer.removeListener("luns:menu", h);
  },
  onZoom(cb) {
    const h = (_e: unknown, z: number) => cb(z);
    ipcRenderer.on("luns:zoom", h);
    return () => ipcRenderer.removeListener("luns:zoom", h);
  },
  setZoom: (z) => ipcRenderer.send("luns:set-zoom", z),
  saveState: (s: RendererState) => ipcRenderer.send("luns:save-state", s),
  healthy: () => ipcRenderer.send("luns:healthy"),
  saveDialog: (name) => ipcRenderer.invoke("luns:save-dialog", name),
  openExternal: (url) => ipcRenderer.invoke("luns:open-external", url),
  copyDiagnostics: (text) => ipcRenderer.invoke("luns:copy-diagnostics", text),
  copyText: (text) => ipcRenderer.send("luns:copy-text", text),
  log: (level, msg) => ipcRenderer.send("luns:log", level, msg),
};

contextBridge.exposeInMainWorld("luns", bridge);
