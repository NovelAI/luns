import { FitAddon } from "@xterm/addon-fit";
import { SearchAddon } from "@xterm/addon-search";
import { WebglAddon } from "@xterm/addon-webgl";
import { Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { useEffect, useRef, useState } from "react";
import * as P from "../api/protocol";
import type { StartExecResult } from "../api/protocol";
import { client, errText } from "../lib/rpc";
import { bridge } from "../lib/session";
import type { DockTab } from "../lib/store";

declare global {
  interface Window {
    // Open terminals by dock tab ID, read by the end-to-end test.
    __lunsTerms?: Record<string, Terminal>;
  }
}

type Phase = "starting" | "running" | "exited" | "lost" | "failed";

const enc = new TextEncoder();

export function TerminalTab({ tab, active }: { tab: DockTab; active: boolean }) {
  const host = useRef<HTMLDivElement>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const searchRef = useRef<SearchAddon | null>(null);
  const [phase, setPhase] = useState<Phase>("starting");
  const [attempt, setAttempt] = useState(0);
  const [find, setFind] = useState("");

  useEffect(() => {
    const term = new Terminal({
      // A plain family list: the WebGL glyph atlas sets canvas ctx.font, which rejects unusual values.
      fontFamily: 'Menlo, "DejaVu Sans Mono", monospace',
      fontSize: 12,
      lineHeight: 1.1,
      cursorBlink: true,
      scrollback: 10000,
      allowProposedApi: true,
      theme: { background: "#07090c", foreground: "#e6e9ee", cursor: "#7cc4ff", selectionBackground: "#2a4a6b" },
    });
    const fit = new FitAddon();
    const search = new SearchAddon();
    term.loadAddon(fit);
    term.loadAddon(search);
    term.open(host.current!);
    // Ctrl+Shift+C copies the selection, as in other terminals on Linux. xterm.js sends nothing to
    // the shell for this key and Chromium has no default action for it, so it did nothing before.
    term.attachCustomKeyEventHandler((e) => {
      if (!(e.ctrlKey && e.shiftKey && !e.altKey && !e.metaKey && e.key.toLowerCase() === "c")) return true;
      if (e.type === "keydown") {
        e.preventDefault();
        if (term.hasSelection()) bridge.copyText(term.getSelection());
      }
      return false;
    });
    // TODO: ENABLE THE WEBGL RENDERER BY DEFAULT. With @xterm/addon-webgl 0.19 on Electron 45
    // glyphs render at a fraction of the cell size on a 2x display, so it is opt-in through
    // localStorage "luns.webglTerminal" = "1" until that is fixed upstream.
    let disposed = false;
    let webglOn = false;
    try {
      webglOn = localStorage.getItem("luns.webglTerminal") === "1";
    } catch {
      webglOn = false;
    }
    if (webglOn) {
      void document.fonts.ready.then(() =>
        requestAnimationFrame(() => {
          if (disposed) return;
          try {
            const webgl = new WebglAddon();
            webgl.onContextLoss(() => webgl.dispose());
            term.loadAddon(webgl);
          } catch {
            // The DOM renderer stays in use.
          }
        }),
      );
    }
    termRef.current = term;
    fitRef.current = fit;
    searchRef.current = search;
    window.__lunsTerms = { ...window.__lunsTerms, [tab.id]: term };
    const ro = new ResizeObserver(() => {
      if (host.current && host.current.offsetParent !== null) {
        try {
          fit.fit();
        } catch {
          // Not laid out yet.
        }
      }
    });
    ro.observe(host.current!);
    return () => {
      disposed = true;
      ro.disconnect();
      term.dispose();
      if (window.__lunsTerms) delete window.__lunsTerms[tab.id];
    };
  }, [tab.id]);

  useEffect(() => {
    if (!active) return;
    requestAnimationFrame(() => {
      try {
        fitRef.current?.fit();
      } catch {
        // Not laid out yet.
      }
      termRef.current?.focus();
    });
  }, [active]);

  // One exec session per attempt. A lost backend connection ends the session; the user restarts it.
  useEffect(() => {
    const term = termRef.current!;
    let stopped = false;
    let session: (() => void) | null = null;
    const start = () => {
      let execId: string | null = null;
      let channel: number | null = null;
      let done = false;
      const offs: (() => void)[] = [];
      setPhase("starting");
      // Size the terminal after layout settles so the shell starts with the real width.
      const begin = () => {
        try {
          fitRef.current?.fit();
        } catch {
          // Hidden.
        }
        client
          .call<StartExecResult>(P.MStartExec, { ref: tab.ref, container: tab.container, cols: term.cols, rows: term.rows })
          .then((r) => {
            if (done) {
              void client.call(P.MCloseExec, { id: r.id }).catch(() => {});
              return;
            }
            execId = r.id;
            channel = r.channel;
            offs.push(client.onBinary(r.channel, (d) => term.write(d)));
            setPhase("running");
            void client.call(P.MResizeExec, { id: r.id, cols: term.cols, rows: term.rows }).catch(() => {});
          })
          .catch((e) => {
            if (done) return;
            setPhase("failed");
            term.writeln(`\r\n\x1b[31m[exec failed: ${errText(e)}]\x1b[0m`);
          });
      };
      requestAnimationFrame(() => requestAnimationFrame(() => !done && begin()));
      const d1 = term.onData((d) => channel !== null && client.sendExecInput(channel, enc.encode(d)));
      const d2 = term.onResize(({ cols, rows }) => execId && void client.call(P.MResizeExec, { id: execId, cols, rows }).catch(() => {}));
      offs.push(
        client.on("execStatus", (ev) => {
          const s = ev.execStatus!;
          if (s.id !== execId || s.running) return;
          setPhase("exited");
          term.writeln(`\r\n\x1b[33m[process exited${s.exitCode !== undefined ? ` with code ${s.exitCode}` : ""}${s.error ? `: ${s.error.message}` : ""}]\x1b[0m`);
        }),
      );
      return () => {
        done = true;
        d1.dispose();
        d2.dispose();
        for (const f of offs) f();
        if (execId && client.status === "open") void client.call(P.MCloseExec, { id: execId }).catch(() => {});
      };
    };
    const tryStart = () => {
      if (!stopped && !session && client.status === "open") session = start();
    };
    const offStatus = client.onStatus(() => {
      if (client.status !== "open" && session) {
        session();
        session = null;
        stopped = true;
        setPhase("lost");
        term.writeln("\r\n\x1b[31m[connection to the luns backend was lost; the session is closed]\x1b[0m");
        return;
      }
      tryStart();
    });
    tryStart();
    return () => {
      stopped = true;
      offStatus();
      session?.();
    };
  }, [attempt, tab.ref, tab.container]);

  return (
    <div className="term-tab" style={{ display: active ? "flex" : "none" }}>
      <div className="dock-toolbar">
        <span className={`phase phase-${phase}`}>{phase}</span>
        {(phase === "exited" || phase === "lost" || phase === "failed") && (
          <button onClick={() => setAttempt((a) => a + 1)} disabled={client.status !== "open"}>
            Restart session
          </button>
        )}
        <span className="spacer" />
        <input
          className="dock-search"
          placeholder="Find in terminal"
          value={find}
          onChange={(e) => setFind(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              if (e.shiftKey) searchRef.current?.findPrevious(find);
              else searchRef.current?.findNext(find);
            }
          }}
        />
      </div>
      <div className="term-host" ref={host} data-testid="terminal" />
    </div>
  );
}
