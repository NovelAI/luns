import { app, BrowserWindow, clipboard, dialog, ipcMain, Menu, nativeImage, session, shell, type MenuItemConstructorOptions } from "electron";
import crypto from "node:crypto";
import os from "node:os";
import path from "node:path";
import { ZOOM_STEPS, type InitInfo, type MenuAction, type RendererState, type SidecarEvent } from "../src/lib/bridge";
import { Logger } from "./log";
import { Sidecar } from "./sidecar";
import { StartupCounter, StateStore, validZoom } from "./state";

if (process.env.LUNS_USER_DATA_DIR) app.setPath("userData", process.env.LUNS_USER_DATA_DIR);

const devURL = process.env.LUNS_DEV_URL || "";
const userData = app.getPath("userData");
const logDir = path.join(userData, "logs");
const log = new Logger(logDir);
const token = crypto.randomBytes(32).toString("hex");

// Chromium sends "Origin: file://" for WebSocket handshakes from file:// pages.
// The dev server origin is added when running under Vite.
const origins = ["file://"];
if (devURL) origins.push(new URL(devURL).origin);

const store = new StateStore(userData);
const startup = new StartupCounter(userData);
const safeMode = startup.previousFailures >= 2;
const loaded = safeMode ? { state: null } : store.load();

let win: BrowserWindow | null = null;
let zoom = loaded.state?.zoom ?? 1;
let quitting = false;
let lastSidecarEvent: SidecarEvent = { phase: "starting", port: null, restarted: false };
let pendingDiagnostics: NodeJS.Timeout | null = null;
const goneTimes: number[] = [];

log.info(`luns ${app.getVersion()} starting; electron ${process.versions.electron}; safe mode ${safeMode} (previous failures ${startup.previousFailures})`);
if (loaded.notice) log.warn(loaded.notice);

function sidecarBin(): string {
  if (app.isPackaged) return path.join(process.resourcesPath, "luns-sidecar");
  return process.env.LUNS_SIDECAR_BIN || path.resolve(__dirname, "..", "..", "bin", "luns-sidecar");
}

const sidecar = new Sidecar({ bin: sidecarBin(), token, origins, logFile: path.join(logDir, "sidecar.log"), log });

function sendSidecar(ev: SidecarEvent): void {
  lastSidecarEvent = ev;
  win?.webContents.send("luns:sidecar", ev);
}

// Inject the token into requests to the current sidecar port only. The renderer never sees it.
function installTokenHeader(port: number): void {
  const filter = { urls: [`ws://127.0.0.1:${port}/*`, `http://127.0.0.1:${port}/*`] };
  let loggedOrigin = false;
  session.defaultSession.webRequest.onBeforeSendHeaders(filter, (details, cb) => {
    const headers = { ...details.requestHeaders, "X-Luns-Token": token };
    if (!loggedOrigin) {
      loggedOrigin = true;
      log.info(`sidecar request origin: ${details.requestHeaders["Origin"] ?? "(none)"}`);
    }
    cb({ requestHeaders: headers });
  });
}

sidecar.on("starting", () => sendSidecar({ phase: "starting", port: null, restarted: lastSidecarEvent.restarted }));
sidecar.on("ready", (port: number, restarted: boolean) => {
  installTokenHeader(port);
  sendSidecar({ phase: "running", port, restarted });
});
sidecar.on("exit", (msg: string) => sendSidecar({ phase: "exited", port: null, restarted: true, message: msg }));

function sendMenu(action: MenuAction): void {
  win?.webContents.send("luns:menu", action);
}

// setZoom applies a zoom factor to the window, saves it, and tells the renderer.
function setZoom(z: number): void {
  const v = validZoom(z);
  if (v === undefined) return;
  zoom = Math.round(v * 100) / 100;
  store.setZoom(zoom);
  if (win && !win.isDestroyed()) {
    win.webContents.setZoomFactor(zoom);
    win.webContents.send("luns:zoom", zoom);
  }
}

// stepZoom moves to the next zoom step in a direction, or back to 100% for 0.
function stepZoom(dir: number): void {
  if (dir === 0) return setZoom(1);
  const next = dir > 0 ? ZOOM_STEPS.find((s) => s > zoom + 0.001) : [...ZOOM_STEPS].reverse().find((s) => s < zoom - 0.001);
  if (next !== undefined) setZoom(next);
}

function copyDiagnostics(sidecarText: string | null): void {
  if (pendingDiagnostics) clearTimeout(pendingDiagnostics);
  pendingDiagnostics = null;
  const lines = [
    `luns ${app.getVersion()}`,
    `Electron ${process.versions.electron}, Chrome ${process.versions.chrome}, Node ${process.versions.node}`,
    `${os.type()} ${os.release()} ${process.arch}`,
    `safe mode: ${safeMode}, previous failed startups: ${startup.previousFailures}`,
    `sidecar: ${lastSidecarEvent.phase}, port ${sidecar.port ?? "none"}, restarts ${sidecar.restarts}, binary ${sidecarBin()}`,
    `logs: ${logDir}`,
    "",
    "== sidecar diagnostics ==",
    sidecarText ?? "(sidecar unavailable)",
    "",
    "== main log (recent) ==",
    log.tail(80),
  ];
  clipboard.writeText(lines.join("\n"));
  log.info("diagnostics copied to clipboard");
}

function buildMenu(): void {
  const isMac = process.platform === "darwin";
  const template: MenuItemConstructorOptions[] = [
    ...(isMac
      ? [
          {
            label: app.name,
            submenu: [
              { role: "about" },
              { type: "separator" },
              { label: "Settings…", accelerator: "CmdOrCtrl+,", click: () => sendMenu("settings") },
              { type: "separator" },
              { role: "hide" },
              { role: "hideOthers" },
              { role: "unhide" },
              { type: "separator" },
              { role: "quit" },
            ] as MenuItemConstructorOptions[],
          },
        ]
      : []),
    {
      label: "File",
      submenu: [
        { label: "New Tab", accelerator: "CmdOrCtrl+T", click: () => sendMenu("new-tab") },
        { label: "Close Tab", accelerator: "CmdOrCtrl+W", click: () => sendMenu("close-tab") },
        { type: "separator" },
        { label: "Create from YAML…", accelerator: "CmdOrCtrl+N", click: () => sendMenu("create") },
        { label: "Port-forwards", click: () => sendMenu("port-forwards") },
        ...(isMac ? [] : ([{ type: "separator" }, { role: "quit" }] as MenuItemConstructorOptions[])),
      ],
    },
    { role: "editMenu" },
    {
      label: "View",
      submenu: [
        { role: "reload" },
        { role: "toggleDevTools" },
        { type: "separator" },
        { label: "Actual Size", accelerator: "CmdOrCtrl+0", click: () => stepZoom(0) },
        { label: "Zoom In", accelerator: "CmdOrCtrl+=", click: () => stepZoom(1) },
        { label: "Zoom In", accelerator: "CmdOrCtrl+Plus", visible: false, acceleratorWorksWhenHidden: true, click: () => stepZoom(1) },
        { label: "Zoom Out", accelerator: "CmdOrCtrl+-", click: () => stepZoom(-1) },
        { type: "separator" },
        { role: "togglefullscreen" },
      ],
    },
    { role: "windowMenu" },
    {
      label: "Help",
      submenu: [
        {
          label: "Copy Diagnostics",
          click: () => {
            // The renderer fetches the sidecar part over its socket; fall back after 4 s.
            if (pendingDiagnostics) clearTimeout(pendingDiagnostics);
            pendingDiagnostics = setTimeout(() => copyDiagnostics(null), 4000);
            sendMenu("copy-diagnostics");
          },
        },
        { label: "Open Logs Folder", click: () => void shell.openPath(logDir) },
      ],
    },
  ];
  Menu.setApplicationMenu(Menu.buildFromTemplate(template));
}

function createWindow(): void {
  const b = store.bounds;
  win = new BrowserWindow({
    width: b?.width ?? 1440,
    height: b?.height ?? 900,
    x: b?.x,
    y: b?.y,
    minWidth: 800,
    minHeight: 500,
    backgroundColor: "#0d1014",
    title: "luns",
    // Linux shows this in the window list when the AppImage has no installed desktop entry.
    ...(process.platform === "linux" ? { icon: app.isPackaged ? path.join(process.resourcesPath, "icon.png") : path.join(__dirname, "../resources/icons/png/512x512.png") } : {}),
    show: false,
    webPreferences: {
      preload: path.join(__dirname, "preload.js"),
      contextIsolation: true,
      sandbox: true,
      nodeIntegration: false,
      spellcheck: false,
    },
  });
  const w = win;
  w.once("ready-to-show", () => w.show());
  // Chromium resets the zoom on navigation and reload, so it is applied after every load.
  w.webContents.on("did-finish-load", () => w.webContents.setZoomFactor(zoom));
  const saveBounds = () => {
    if (!w.isDestroyed() && !w.isMinimized() && !w.isFullScreen()) store.setBounds(w.getBounds());
  };
  w.on("resize", saveBounds);
  w.on("move", saveBounds);
  w.on("closed", () => {
    win = null;
  });
  w.webContents.setWindowOpenHandler(({ url }) => {
    if (/^https?:\/\//.test(url)) void shell.openExternal(url);
    return { action: "deny" };
  });
  w.webContents.on("will-navigate", (e, url) => {
    if (devURL && url.startsWith(devURL)) return;
    if (!url.startsWith("file://")) e.preventDefault();
  });
  w.webContents.on("render-process-gone", (_e, details) => {
    log.error(`renderer gone: ${details.reason} (exit code ${details.exitCode})`);
    const now = Date.now();
    goneTimes.push(now);
    while (goneTimes.length && now - goneTimes[0] > 60_000) goneTimes.shift();
    if (goneTimes.length > 5) {
      log.error("renderer crashed more than 5 times in a minute; not reloading");
      dialog.showErrorBox("luns", `The window crashed repeatedly (${details.reason}). See ${log.file}.`);
      return;
    }
    setTimeout(() => {
      if (!w.isDestroyed()) w.webContents.reload();
    }, 500);
  });
  w.webContents.on("unresponsive", () => log.warn("renderer unresponsive"));
  w.webContents.on("console-message", (e) => {
    if (e.level === "error") log.warn(`renderer console: ${e.message}`);
  });
  if (devURL) void w.loadURL(devURL);
  else void w.loadFile(path.join(__dirname, "..", "dist", "index.html"));
}

ipcMain.handle("luns:init", (): InitInfo => ({
  port: sidecar.port,
  safeMode,
  failures: startup.previousFailures,
  stateNotice: loaded.notice,
  state: loaded.state,
  zoom,
  appVersion: app.getVersion(),
  electronVersion: process.versions.electron,
  chromeVersion: process.versions.chrome,
  platform: process.platform,
  arch: process.arch,
  logDir,
}));
ipcMain.on("luns:save-state", (_e, s: RendererState) => store.setRenderer(s));
ipcMain.on("luns:set-zoom", (_e, z: number) => setZoom(Number(z)));
ipcMain.on("luns:healthy", () => {
  startup.healthy();
  log.info("renderer reported healthy");
});
ipcMain.handle("luns:save-dialog", async (_e, name: string) => {
  const r = await dialog.showSaveDialog(win!, { defaultPath: path.join(app.getPath("downloads"), String(name)) });
  return r.canceled || !r.filePath ? null : r.filePath;
});
ipcMain.handle("luns:open-external", async (_e, url: string) => {
  // Only local port-forward URLs are opened from the renderer.
  if (/^https?:\/\/(127\.0\.0\.1|localhost)(:\d+)?(\/|$)/.test(String(url))) await shell.openExternal(url);
});
ipcMain.handle("luns:copy-diagnostics", (_e, text: string | null) => copyDiagnostics(text));
ipcMain.on("luns:copy-text", (_e, text: string) => clipboard.writeText(String(text)));
ipcMain.on("luns:log", (_e, level: string, msg: string) => log.write(`renderer-${level}`, String(msg)));

app.on("before-quit", (e) => {
  store.flush();
  if (quitting) return;
  quitting = true;
  if (sidecar.running) {
    e.preventDefault();
    void sidecar.stop().then(() => app.quit());
  }
});

app.on("window-all-closed", () => app.quit());

process.on("uncaughtException", (e) => log.error(`uncaught: ${e.stack ?? e.message}`));

void app.whenReady().then(() => {
  // A packaged app takes its Dock icon from the bundle; an unpackaged run (make run-gui) is the
  // stock Electron app and would show Electron's icon.
  if (process.platform === "darwin" && !app.isPackaged) {
    app.dock?.setIcon(nativeImage.createFromPath(path.join(__dirname, "../resources/icons/png/512x512.png")));
  }
  buildMenu();
  createWindow();
  sidecar.start();
});
