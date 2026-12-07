import fs from "node:fs";
import path from "node:path";

const MAX_BYTES = 5 * 1024 * 1024;

// Logger appends to a file in the logs directory and keeps recent lines for diagnostics.
export class Logger {
  private fd: number | null = null;
  private recent: string[] = [];
  readonly file: string;

  constructor(readonly dir: string) {
    fs.mkdirSync(dir, { recursive: true });
    this.file = path.join(dir, "main.log");
    try {
      if (fs.statSync(this.file).size > MAX_BYTES) fs.renameSync(this.file, this.file + ".1");
    } catch {
      // No previous log.
    }
    try {
      this.fd = fs.openSync(this.file, "a");
    } catch {
      this.fd = null;
    }
  }

  write(level: string, msg: string): void {
    const line = `${new Date().toISOString()} ${level.toUpperCase()} ${msg}`;
    this.recent.push(line);
    if (this.recent.length > 300) this.recent.splice(0, this.recent.length - 300);
    if (this.fd !== null) {
      try {
        fs.writeSync(this.fd, line + "\n");
      } catch {
        // Logging must never crash the app.
      }
    }
    if (!process.env.LUNS_QUIET) console.log(line);
  }

  info(msg: string): void {
    this.write("info", msg);
  }
  warn(msg: string): void {
    this.write("warn", msg);
  }
  error(msg: string): void {
    this.write("error", msg);
  }

  tail(n: number): string {
    return this.recent.slice(-n).join("\n");
  }
}
