// Types shared by the Electron main process, the preload script, and the renderer.
import type { GVR, ObjectRef, SearchSpec, SortSpec } from "../api/types";

// Version 2 added column layouts and dropped the per-tab Wide toggle. Version 1 files load with that toggle ignored.
// Pinned tabs added only optional tab fields, so the version stays 2: an older build loads the file and drops them.
export const STATE_VERSION = 2;
export const COMPATIBLE_STATE_VERSIONS = [1, 2];

// Zoom factors offered by Settings and stepped through by the View menu.
export const ZOOM_STEPS = [0.5, 0.67, 0.75, 0.8, 0.9, 1, 1.1, 1.25, 1.5, 1.75, 2];

export interface SavedTab {
  context: string;
  gvr: GVR;
  namespaces: string[];
  search: SearchSpec;
  sort: SortSpec;
  pinned?: boolean;
  // A pinned tab also keeps its selection and open detail. Unpinned tabs leave them out, so a
  // launch does not open a detail watch for every restored tab.
  selected?: number;
  selectedKey?: string;
  scrollTop?: number;
  detail?: ObjectRef;
}

// ColumnLayout is the user's column order and hidden columns for one kind.
// Columns missing from order keep their position after the ordered ones.
export interface ColumnLayout {
  order: string[];
  hidden: string[];
}

export interface Bounds {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface SavedState {
  version: number;
  tabs: SavedTab[];
  activeTab: number;
  bounds?: Bounds;
  // Column widths in pixels, keyed by "group/version/resource" then column name.
  columnWidths: Record<string, Record<string, number>>;
  // Column order and visibility, keyed like columnWidths.
  columnLayout: Record<string, ColumnLayout>;
  dockHeight?: number;
  detailWidth?: number;
  // Zoom factor of the window, 1 for 100%.
  zoom?: number;
}

// The part of the saved state the renderer owns. Main owns the window bounds and the zoom.
export type RendererState = Omit<SavedState, "version" | "bounds" | "zoom">;

export interface InitInfo {
  port: number | null;
  safeMode: boolean;
  failures: number;
  stateNotice?: string;
  state: SavedState | null;
  zoom: number;
  appVersion: string;
  electronVersion: string;
  chromeVersion: string;
  platform: string;
  arch: string;
  logDir: string;
}

export type SidecarPhase = "starting" | "running" | "exited";

export interface SidecarEvent {
  phase: SidecarPhase;
  port: number | null;
  // True when this start follows an unexpected exit.
  restarted: boolean;
  message?: string;
}

export type MenuAction = "new-tab" | "close-tab" | "create" | "settings" | "copy-diagnostics" | "port-forwards";

export interface LunsBridge {
  init(): Promise<InitInfo>;
  onSidecar(cb: (ev: SidecarEvent) => void): () => void;
  onMenu(cb: (action: MenuAction) => void): () => void;
  onZoom(cb: (zoom: number) => void): () => void;
  setZoom(zoom: number): void;
  saveState(state: RendererState): void;
  healthy(): void;
  saveDialog(defaultName: string): Promise<string | null>;
  openExternal(url: string): Promise<void>;
  copyDiagnostics(sidecarText: string | null): Promise<void>;
  copyText(text: string): void;
  log(level: "info" | "warn" | "error", message: string): void;
}
