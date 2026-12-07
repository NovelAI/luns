// WebSocket client for the luns sidecar protocol.
import type { Event as CoreEvent, Error as CoreError } from "../api/types";
import type { EventMessage, Response } from "../api/protocol";
import { FrameExecInput, FrameExecOutput } from "../api/protocol";

export class RpcError extends Error {
  kind: string;
  detail?: string;
  constructor(e: CoreError) {
    super(e.message);
    this.kind = e.kind;
    this.detail = e.detail;
  }
}

export type ConnStatus = "down" | "connecting" | "open";

interface Pending {
  resolve: (v: unknown) => void;
  reject: (e: unknown) => void;
  timer: ReturnType<typeof setTimeout>;
}

type EventListener = (ev: CoreEvent) => void;

export class Client {
  private ws: WebSocket | null = null;
  private port: number | null = null;
  private nextId = 1;
  private pending = new Map<number, Pending>();
  private listeners = new Map<string, Set<EventListener>>();
  private binListeners = new Map<number, (data: Uint8Array) => void>();
  private statusListeners = new Set<() => void>();
  private retryTimer: ReturnType<typeof setTimeout> | null = null;
  private retryDelay = 500;
  status: ConnStatus = "down";
  // gen increments on every successful open. Per-connection resources must be reopened when it changes.
  gen = 0;

  setPort(port: number | null): void {
    if (port === this.port && this.ws) return;
    this.port = port;
    this.retryDelay = 500;
    this.teardown();
    if (port !== null) this.connect();
    else this.setStatus("down");
  }

  private teardown(): void {
    if (this.retryTimer) clearTimeout(this.retryTimer);
    this.retryTimer = null;
    const ws = this.ws;
    this.ws = null;
    if (ws) {
      ws.onclose = ws.onmessage = ws.onopen = ws.onerror = null;
      try {
        ws.close();
      } catch {
        // Already closed.
      }
    }
    this.failPending("connection closed");
  }

  private failPending(msg: string): void {
    for (const [, p] of this.pending) {
      clearTimeout(p.timer);
      p.reject(new RpcError({ kind: "Unreachable", message: msg }));
    }
    this.pending.clear();
  }

  private setStatus(s: ConnStatus): void {
    this.status = s;
    for (const l of this.statusListeners) l();
  }

  private connect(): void {
    if (this.port === null) return;
    this.setStatus("connecting");
    const ws = new WebSocket(`ws://127.0.0.1:${this.port}/ws`);
    ws.binaryType = "arraybuffer";
    this.ws = ws;
    ws.onopen = () => {
      this.retryDelay = 500;
      this.gen++;
      this.setStatus("open");
    };
    ws.onmessage = (m) => {
      if (typeof m.data === "string") this.handleText(m.data);
      else this.handleBinary(new Uint8Array(m.data as ArrayBuffer));
    };
    ws.onclose = () => {
      if (this.ws !== ws) return;
      this.ws = null;
      this.failPending("connection closed");
      this.setStatus("connecting");
      this.retryTimer = setTimeout(() => this.connect(), this.retryDelay);
      this.retryDelay = Math.min(this.retryDelay * 2, 5000);
    };
  }

  private handleText(data: string): void {
    let msg: Response & Partial<EventMessage>;
    try {
      msg = JSON.parse(data);
    } catch {
      return;
    }
    if (msg.event) {
      const set = this.listeners.get(msg.event.type);
      if (set) for (const l of set) l(msg.event);
      const all = this.listeners.get("*");
      if (all) for (const l of all) l(msg.event);
      return;
    }
    const p = this.pending.get(msg.id);
    if (!p) return;
    this.pending.delete(msg.id);
    clearTimeout(p.timer);
    if (msg.error) p.reject(new RpcError(msg.error));
    else p.resolve(msg.result ?? null);
  }

  private handleBinary(buf: Uint8Array): void {
    if (buf.length < 5 || buf[0] !== FrameExecOutput) return;
    const ch = new DataView(buf.buffer, buf.byteOffset, buf.byteLength).getUint32(1, false);
    this.binListeners.get(ch)?.(buf.subarray(5));
  }

  call<T>(method: string, params?: unknown, timeoutMs = 330_000): Promise<T> {
    const ws = this.ws;
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      return Promise.reject(new RpcError({ kind: "Unreachable", message: "not connected to the luns backend" }));
    }
    const id = this.nextId++;
    return new Promise<T>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new RpcError({ kind: "Unreachable", message: `${method} timed out` }));
      }, timeoutMs);
      this.pending.set(id, { resolve: resolve as (v: unknown) => void, reject, timer });
      ws.send(JSON.stringify(params === undefined ? { id, method } : { id, method, params }));
    });
  }

  on(type: string, fn: EventListener): () => void {
    let set = this.listeners.get(type);
    if (!set) this.listeners.set(type, (set = new Set()));
    set.add(fn);
    return () => set!.delete(fn);
  }

  onStatus(fn: () => void): () => void {
    this.statusListeners.add(fn);
    return () => this.statusListeners.delete(fn);
  }

  onBinary(channel: number, fn: (data: Uint8Array) => void): () => void {
    this.binListeners.set(channel, fn);
    return () => {
      if (this.binListeners.get(channel) === fn) this.binListeners.delete(channel);
    };
  }

  sendExecInput(channel: number, data: Uint8Array): void {
    const ws = this.ws;
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    const buf = new Uint8Array(5 + data.length);
    buf[0] = FrameExecInput;
    new DataView(buf.buffer).setUint32(1, channel, false);
    buf.set(data, 5);
    ws.send(buf);
  }
}

export const client = new Client();

export function errText(e: unknown): string {
  if (e instanceof RpcError) return e.message;
  if (e instanceof Error) return e.message;
  return String(e);
}
