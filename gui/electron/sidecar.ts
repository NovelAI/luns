import { spawn, type ChildProcess } from "node:child_process";
import { EventEmitter } from "node:events";
import readline from "node:readline";
import type { Logger } from "./log";

const START_TIMEOUT_MS = 30_000;
const MAX_BACKOFF_MS = 30_000;

export interface SidecarOptions {
  bin: string;
  token: string;
  origins: string[];
  logFile: string;
  log: Logger;
}

// Sidecar spawns luns-sidecar and restarts it with backoff when it exits.
// Events: "ready" (port, restarted), "exit" (message), "starting".
export class Sidecar extends EventEmitter {
  port: number | null = null;
  restarts = 0;
  private proc: ChildProcess | null = null;
  private stopping = false;
  private backoff = 1000;
  private startedAt = 0;
  private restartTimer: NodeJS.Timeout | null = null;
  private startTimer: NodeJS.Timeout | null = null;
  private crashed = false;

  constructor(private o: SidecarOptions) {
    super();
  }

  start(): void {
    if (this.stopping) return;
    const { log } = this.o;
    log.info(`starting sidecar ${this.o.bin}`);
    this.emit("starting");
    let proc: ChildProcess;
    try {
      proc = spawn(this.o.bin, [], {
        env: {
          ...process.env,
          LUNS_TOKEN: this.o.token,
          LUNS_ORIGINS: this.o.origins.join(","),
          LUNS_LOG_FILE: this.o.logFile,
        },
        stdio: ["pipe", "pipe", "pipe"],
      });
    } catch (e) {
      log.error(`spawn failed: ${(e as Error).message}`);
      this.scheduleRestart(`spawn failed: ${(e as Error).message}`);
      return;
    }
    this.proc = proc;
    this.startedAt = Date.now();
    proc.on("error", (e) => log.error(`sidecar process error: ${e.message}`));
    proc.stdin?.on("error", () => {});
    const out = readline.createInterface({ input: proc.stdout! });
    out.on("line", (line) => {
      const m = /^LUNS_LISTENING (\d+)/.exec(line);
      if (m && this.proc === proc) {
        if (this.startTimer) clearTimeout(this.startTimer);
        this.port = Number(m[1]);
        log.info(`sidecar listening on 127.0.0.1:${this.port} after ${Date.now() - this.startedAt} ms`);
        this.emit("ready", this.port, this.crashed);
        return;
      }
      log.info(`sidecar stdout: ${line}`);
    });
    const err = readline.createInterface({ input: proc.stderr! });
    err.on("line", (line) => log.warn(`sidecar stderr: ${line}`));
    this.startTimer = setTimeout(() => {
      if (this.proc === proc && this.port === null) {
        log.error("sidecar did not report a port in time; killing it");
        proc.kill("SIGKILL");
      }
    }, START_TIMEOUT_MS);
    proc.on("exit", (code, signal) => {
      if (this.startTimer) clearTimeout(this.startTimer);
      if (this.proc !== proc) return;
      this.proc = null;
      this.port = null;
      const msg = `sidecar exited (code ${code ?? "none"}, signal ${signal ?? "none"})`;
      if (this.stopping) {
        log.info(msg);
        return;
      }
      log.error(msg);
      this.scheduleRestart(msg);
    });
  }

  private scheduleRestart(msg: string): void {
    this.crashed = true;
    this.restarts++;
    if (Date.now() - this.startedAt > 60_000) this.backoff = 1000;
    const delay = this.backoff;
    this.backoff = Math.min(this.backoff * 2, MAX_BACKOFF_MS);
    this.emit("exit", `${msg}; restarting in ${Math.round(delay / 1000)} s`);
    this.restartTimer = setTimeout(() => this.start(), delay);
  }

  // stop closes stdin, sends SIGTERM, and sends SIGKILL after 2 s.
  stop(): Promise<void> {
    this.stopping = true;
    if (this.restartTimer) clearTimeout(this.restartTimer);
    if (this.startTimer) clearTimeout(this.startTimer);
    const proc = this.proc;
    if (!proc || proc.exitCode !== null) return Promise.resolve();
    return new Promise((resolve) => {
      const kill = setTimeout(() => {
        this.o.log.warn("sidecar did not exit after SIGTERM; sending SIGKILL");
        proc.kill("SIGKILL");
      }, 2000);
      proc.once("exit", () => {
        clearTimeout(kill);
        resolve();
      });
      proc.stdin?.end();
      proc.kill("SIGTERM");
    });
  }

  get running(): boolean {
    return this.proc !== null;
  }
}
