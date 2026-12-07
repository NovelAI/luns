import type { CSSProperties } from "react";

// Parses terminal SGR sequences in log lines into styled runs. Every other
// escape sequence and control character is dropped.

export interface AnsiStyle {
  fg?: string;
  bg?: string;
  bold?: boolean;
  dim?: boolean;
  italic?: boolean;
  underline?: boolean;
  strike?: boolean;
  inverse?: boolean;
}

export interface AnsiRun {
  text: string;
  style: AnsiStyle | null;
}

// The 16 base colours, tuned for contrast on the dark log background.
const BASE = [
  "#5c6370", "#ff6b6b", "#5fd38d", "#f2c94c", "#6cb6ff", "#d38cff", "#4fd1d9", "#d7dce2",
  "#8691a0", "#ff8f8f", "#7ee8a6", "#ffe08a", "#9ccbff", "#e2b0ff", "#7fe7ee", "#ffffff",
];

function color256(n: number): string | undefined {
  if (n < 0 || n > 255) return undefined;
  if (n < 16) return BASE[n];
  if (n < 232) {
    const i = n - 16;
    const v = (c: number) => (c === 0 ? 0 : 55 + c * 40);
    return `rgb(${v(Math.floor(i / 36))},${v(Math.floor(i / 6) % 6)},${v(i % 6)})`;
  }
  const g = 8 + (n - 232) * 10;
  return `rgb(${g},${g},${g})`;
}

// extColor reads a 38/48 extended colour starting at codes[i] (the 5 or 2) and returns it with the next index.
function extColor(codes: number[], i: number): [string | undefined, number] {
  if (codes[i] === 5) return [color256(codes[i + 1]), i + 2];
  if (codes[i] === 2) {
    const [r, g, b] = [codes[i + 1], codes[i + 2], codes[i + 3]].map((x) => Math.max(0, Math.min(255, x ?? 0)));
    return [`rgb(${r},${g},${b})`, i + 4];
  }
  return [undefined, i + 1];
}

function applySGR(st: AnsiStyle, params: string): AnsiStyle {
  const codes = params === "" ? [0] : params.split(/[;:]/).map((x) => (x === "" ? 0 : Number(x)));
  let s = { ...st };
  for (let i = 0; i < codes.length; ) {
    const c = codes[i++];
    if (c === 0) s = {};
    else if (c === 1) s.bold = true;
    else if (c === 2) s.dim = true;
    else if (c === 3) s.italic = true;
    else if (c === 4) s.underline = true;
    else if (c === 7) s.inverse = true;
    else if (c === 9) s.strike = true;
    else if (c === 22) s.bold = s.dim = false;
    else if (c === 23) s.italic = false;
    else if (c === 24) s.underline = false;
    else if (c === 27) s.inverse = false;
    else if (c === 29) s.strike = false;
    else if (c >= 30 && c <= 37) s.fg = BASE[c - 30];
    else if (c >= 90 && c <= 97) s.fg = BASE[c - 90 + 8];
    else if (c === 39) s.fg = undefined;
    else if (c >= 40 && c <= 47) s.bg = BASE[c - 40];
    else if (c >= 100 && c <= 107) s.bg = BASE[c - 100 + 8];
    else if (c === 49) s.bg = undefined;
    else if (c === 38 || c === 48) {
      const [col, next] = extColor(codes, i);
      i = next;
      if (c === 38) s.fg = col;
      else s.bg = col;
    }
  }
  return s;
}

const empty = (s: AnsiStyle) => !s.fg && !s.bg && !s.bold && !s.dim && !s.italic && !s.underline && !s.strike && !s.inverse;

// parseAnsi splits a line into runs. Lines without an escape character return one unstyled run.
export function parseAnsi(line: string): AnsiRun[] {
  if (!/[\x00-\x08\x0b-\x1f\x7f]/.test(line)) return [{ text: line, style: null }];
  const runs: AnsiRun[] = [];
  let style: AnsiStyle = {};
  let buf = "";
  const flush = () => {
    if (buf) runs.push({ text: buf, style: empty(style) ? null : style });
    buf = "";
  };
  for (let i = 0; i < line.length; i++) {
    const ch = line.charCodeAt(i);
    if (ch === 0x1b) {
      const next = line[i + 1];
      if (next === "[") {
        // CSI: parameter and intermediate bytes, then a final byte in @ to ~.
        let j = i + 2;
        while (j < line.length && !/[@-~]/.test(line[j])) j++;
        if (line[j] === "m" && /^[0-9;:]*$/.test(line.slice(i + 2, j))) {
          flush();
          style = applySGR(style, line.slice(i + 2, j));
        }
        i = j;
      } else if (next === "]" || next === "P" || next === "X" || next === "^" || next === "_") {
        // String sequences end with BEL or ST (ESC \).
        let j = i + 2;
        while (j < line.length && line.charCodeAt(j) !== 0x07 && !(line.charCodeAt(j) === 0x1b && line[j + 1] === "\\")) j++;
        i = line.charCodeAt(j) === 0x1b ? j + 1 : j;
      } else {
        i += 1;
      }
    } else if (ch === 0x09) {
      buf += "\t";
    } else if (ch < 0x20 || ch === 0x7f) {
      // Other control characters are dropped.
    } else {
      buf += line[i];
    }
  }
  flush();
  return runs;
}

// cssOf turns a style into inline CSS.
export function cssOf(s: AnsiStyle): CSSProperties {
  let fg = s.fg;
  let bg = s.bg;
  if (s.inverse) [fg, bg] = [bg ?? "#07090c", fg ?? "#dfe3e9"];
  const deco = [s.underline && "underline", s.strike && "line-through"].filter(Boolean).join(" ");
  return {
    color: fg,
    background: bg,
    fontWeight: s.bold ? 700 : undefined,
    opacity: s.dim ? 0.65 : undefined,
    fontStyle: s.italic ? "italic" : undefined,
    textDecoration: deco || undefined,
  };
}
