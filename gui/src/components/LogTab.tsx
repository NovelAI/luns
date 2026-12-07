import { useVirtualizer } from "@tanstack/react-virtual";
import { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import * as P from "../api/protocol";
import type { LogFilterLines, LogLines, LogOptions, LogPod, LogSearchResult, LogSource, LogStatus, SearchSpec } from "../api/types";
import { cssOf, parseAnsi } from "../lib/ansi";
import { colorFor } from "../lib/color";
import { num } from "../lib/format";
import { isWorkload } from "../lib/kinds";
import { client, errText } from "../lib/rpc";
import { bridge } from "../lib/session";
import { toast, useStore, type DockTab } from "../lib/store";
import { seqGate } from "../lib/seq";

const LINE_H = 16;
const HEAD_H = 22;
const MAX_READ = 5000;
// The source column of a workload log fits this many characters at most; longer names are cut.
const MAX_SRC_CH = 28;
// The pod error banner names this many pods at most, so a workload of many failing pods leaves room for the log.
const MAX_POD_ERRORS = 3;
// filterLog with an empty query pages the lines that the source filter keeps.
const ALL: SearchSpec = { query: "", caseSensitive: false, regex: false };

// LogText renders one line with its SGR colours and styles.
const LogText = memo(function LogText({ text }: { text: string }) {
  const runs = parseAnsi(text);
  if (runs.length === 1 && !runs[0].style) return <>{runs[0].text}</>;
  return (
    <>
      {runs.map((r, i) =>
        r.style ? (
          <span key={i} style={cssOf(r.style)}>
            {r.text}
          </span>
        ) : (
          r.text
        ),
      )}
    </>
  );
});

interface Chunk {
  // offset is the list index of lines[0].
  offset: number;
  lines: string[];
  // numbers holds the log line number of each line; null when it equals the list index.
  numbers: number[] | null;
  // src holds the pod and container of each line of a workload log.
  src: (LogSource | undefined)[] | null;
  epoch: number;
  fver: number;
  // logLines is the log's line count when the range was read. A narrowed list rereads when it grows.
  logLines: number;
}

// Sel is the pods and containers picked in the pods strip; an empty list keeps all.
interface Sel {
  pods: string[];
  containers: string[];
}
const NO_SEL: Sel = { pods: [], containers: [] };
const selEmpty = (s: Sel) => s.pods.length === 0 && s.containers.length === 0;
const toggled = (list: string[], v: string) => (list.includes(v) ? list.filter((x) => x !== v) : [...list, v]);

function sourcesOf(r: { sources?: LogSource[]; sourceIndex?: number[] }, n: number): (LogSource | undefined)[] | null {
  const idx = r.sourceIndex;
  if (!idx) return null;
  const s = r.sources ?? [];
  return Array.from({ length: n }, (_, i) => s[idx[i]]);
}

// narrowedIndex finds the position of a log line among the lines the source filter keeps, by binary
// search over filterLog. A line the filter drops gives the position of the next kept line.
async function narrowedIndex(id: string, line: number): Promise<{ index: number; total: number }> {
  const at = (offset: number) => client.call<LogFilterLines>(P.MFilterLog, { id, search: ALL, offset, limit: 1 });
  const head = await at(0);
  let lo = 0;
  let hi = head.total;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    const n = (await at(mid)).numbers?.[0];
    if (n !== undefined && n < line) lo = mid + 1;
    else hi = mid;
  }
  return { index: lo, total: head.total };
}

const POD_STATE: Record<string, string> = { Following: "following", Done: "done", Gone: "gone" };

// withPods keeps the pod list of the previous status when a status event leaves it out, which core
// does while the list does not change.
const withPods = (prev: LogStatus | null, s: LogStatus): LogStatus => (s.pods === undefined && prev?.pods ? { ...s, pods: prev.pods } : s);

export function LogTab({ tab, active }: { tab: DockTab; active: boolean }) {
  const conn = useStore((s) => s.conn);
  const gen = useStore((s) => s.gen);
  const workload = isWorkload(tab.ref.gvr);
  const [previous, setPrevious] = useState(false);
  const [timestamps, setTimestamps] = useState(false);
  const [follow, setFollow] = useState(true);
  const [st, setSt] = useState<LogStatus | null>(null);
  const [openErr, setOpenErr] = useState<string | null>(null);
  const [chunk, setChunk] = useState<Chunk | null>(null);
  const [query, setQuery] = useState("");
  const [caseSensitive, setCaseSensitive] = useState(false);
  const [matches, setMatches] = useState<LogSearchResult | null>(null);
  const [cur, setCur] = useState(0);
  const [sel, setSel] = useState<Sel>(NO_SEL);
  // view is the line space the list shows: every line, or the lines the source filter keeps, which
  // filterLog pages. fver changes whenever it does, so ranges read for another space are dropped.
  const [view, setView] = useState({ narrowed: false, fver: 0 });
  // ftotal is the number of lines a narrowed list holds, from the last filterLog call.
  const [ftotal, setFtotal] = useState(0);
  const logId = useRef<string | null>(null);
  const scroller = useRef<HTMLDivElement>(null);
  const range = useRef({ start: 0, end: 0 });
  const fetching = useRef({ inflight: false, dirty: false });
  const stRef = useRef<LogStatus | null>(null);
  stRef.current = st;
  const viewRef = useRef(view);
  viewRef.current = view;
  const selRef = useRef(sel);
  const followRef = useRef(follow);
  followRef.current = follow;
  const queryRef = useRef(query);
  queryRef.current = query;
  const fullRequested = useRef(false);
  const selChain = useRef<Promise<void>>(Promise.resolve());
  // pending is a list position to scroll to once the list has rendered with enough lines.
  const pending = useRef<{ index: number; align: "start" | "center" } | null>(null);
  const [scrollReq, setScrollReq] = useState(0);

  const options: LogOptions = { container: tab.container, previous, timestamps, follow: !previous };
  const sourcesOpt = (s: Sel) => (workload && !selEmpty(s) ? s : undefined);

  // Open the stream; reopen after a reconnect or an option change. The source filter carries over.
  useEffect(() => {
    if (conn !== "open") return;
    let id: string | null = null;
    let closed = false;
    const early: LogStatus[] = [];
    const newer = seqGate();
    const sent = selRef.current;
    setSt(null);
    setChunk(null);
    setMatches(null);
    setOpenErr(null);
    setFtotal(0);
    setView((v) => ({ narrowed: !selEmpty(sent), fver: v.fver + 1 }));
    fullRequested.current = false;
    const off = client.on("logStatus", (ev) => {
      const s = ev.logStatus!;
      if (id === null) early.push(s);
      else if (s.id === id && newer(s.seq)) setSt((prev) => withPods(prev, s));
    });
    client.call<string>(P.MOpenLog, { ref: tab.ref, options: { ...options, sources: sourcesOpt(sent) } }).then(
      (v) => {
        if (closed) {
          void client.call(P.MCloseLog, { id: v }).catch(() => {});
          return;
        }
        id = v;
        logId.current = v;
        for (const s of early) if (s.id === v && newer(s.seq)) setSt((prev) => withPods(prev, s));
        // The pods strip changed while the stream opened.
        if (selRef.current !== sent) applySel(selRef.current);
      },
      (e) => !closed && setOpenErr(errText(e)),
    );
    return () => {
      closed = true;
      off();
      logId.current = null;
      if (id) void client.call(P.MCloseLog, { id }).catch(() => {});
    };
    // options is derived from previous and timestamps.
  }, [conn, gen, previous, timestamps, tab.ref, tab.container]);

  const total = view.narrowed ? ftotal : (st?.lines ?? 0);
  const virt = useVirtualizer({
    count: total,
    getScrollElement: () => scroller.current,
    estimateSize: () => LINE_H,
    overscan: 40,
    paddingStart: HEAD_H,
  });

  const fetchLines = useCallback(() => {
    const id = logId.current;
    const s = stRef.current;
    const { narrowed, fver } = viewRef.current;
    if (!id || !s || (!narrowed && s.lines === 0)) return;
    const f = fetching.current;
    if (f.inflight) {
      f.dirty = true;
      return;
    }
    f.inflight = true;
    const start = Math.max(0, range.current.start - 200);
    const limit = Math.min(MAX_READ, range.current.end - start + 200);
    const logLines = s.lines;
    const req = narrowed
      ? client.call<LogFilterLines>(P.MFilterLog, { id, search: ALL, offset: start, limit })
      : client.call<LogLines>(P.MLogLines, { id, offset: start, limit });
    req
      .then((r) => {
        if (logId.current !== id || r.epoch !== stRef.current?.epoch || viewRef.current.fver !== fver) return;
        const lines = r.lines ?? [];
        const numbers = narrowed ? ((r as LogFilterLines).numbers ?? []) : null;
        setChunk({ offset: r.offset, lines, numbers, src: sourcesOf(r, lines.length), epoch: r.epoch, fver, logLines });
        if (narrowed) setFtotal(r.total);
      })
      .catch(() => {})
      .finally(() => {
        f.inflight = false;
        if (f.dirty) {
          f.dirty = false;
          fetchLines();
        }
      });
  }, []);

  const items = virt.getVirtualItems();
  const first = items[0]?.index ?? 0;
  const last = items.length ? items[items.length - 1].index + 1 : 0;
  range.current = { start: first, end: last };
  // vc is the chunk when it belongs to the current line space.
  const vc = chunk && chunk.epoch === st?.epoch && chunk.fver === view.fver ? chunk : null;

  // lineAt is the log line number at a list index, when known.
  const lineAt = (i: number): number | undefined => {
    if (!view.narrowed) return i;
    return vc?.numbers?.[i - vc.offset];
  };

  // scrollTo scrolls to a list position once the list holds it.
  const scrollTo = (index: number, align: "start" | "center") => {
    pending.current = { index, align };
    setScrollReq((n) => n + 1);
  };
  useLayoutEffect(() => {
    const p = pending.current;
    if (!p || total === 0) return;
    pending.current = null;
    virt.scrollToIndex(Math.min(p.index, total - 1), { align: p.align });
  }, [total, scrollReq, virt]);

  // keepLine scrolls a list, after its line space changed, so that a log line stays at the top.
  const keepLine = async (id: string, line: number, narrowed: boolean) => {
    if (!narrowed) {
      scrollTo(line, "start");
      return;
    }
    const fver = viewRef.current.fver;
    try {
      const r = await narrowedIndex(id, line);
      if (logId.current !== id || viewRef.current.fver !== fver) return;
      setFtotal(r.total);
      scrollTo(r.index, "start");
    } catch {
      // The list stays where it is.
    }
  };

  // applySel sets the source filter in core, then switches the list to the lines it keeps. Calls
  // run one after another, so core ends with the last selection.
  const applySel = (next: Sel) => {
    setSel(next);
    selRef.current = next;
    selChain.current = selChain.current.then(async () => {
      const id = logId.current;
      // Without a stream the next open sends the selection.
      if (!id) return;
      const top = followRef.current ? undefined : lineAt(first);
      try {
        await client.call(P.MSetLogSources, { id, sources: next });
      } catch (e) {
        toast("error", "Filtering the log failed", errText(e));
        return;
      }
      if (logId.current !== id || selRef.current !== next) return;
      const narrowed = !selEmpty(next);
      setChunk(null);
      setFtotal(0);
      const fver = viewRef.current.fver + 1;
      viewRef.current = { narrowed, fver };
      setView(viewRef.current);
      if (top !== undefined) await keepLine(id, top, narrowed);
      if (queryRef.current) void runSearch();
    });
  };

  // Keep the visible lines in place when the full log replaces the tail. Core reports where the old
  // first line went; lines above the old top line moved at least as far.
  const prevEpoch = useRef<number | null>(null);
  useLayoutEffect(() => {
    if (!st) return;
    if (prevEpoch.current !== null && st.epoch !== prevEpoch.current) {
      const el = scroller.current;
      const moved = st.oldFirstLine;
      if (view.narrowed) {
        // The old range is still in chunk: find the top line, then where it moved to.
        const top = chunk && chunk.fver === view.fver ? chunk.numbers?.[first - chunk.offset] : undefined;
        if (top !== undefined && logId.current) void keepLine(logId.current, top + moved, true);
      } else if (el && moved > 0) el.scrollTop += moved * LINE_H;
      setChunk(null);
      if (query) void runSearch();
    }
    prevEpoch.current = st.epoch;
  }, [st?.epoch]);

  // Follow: stick to the bottom as lines arrive.
  useLayoutEffect(() => {
    if (follow && active && total > 0) virt.scrollToIndex(total - 1, { align: "end" });
  }, [total, follow, active, virt]);

  useEffect(() => {
    if (!st) return;
    const c = vc;
    const covered = c && first >= c.offset && Math.min(last, total) <= c.offset + c.lines.length;
    // A narrowed list learns its length from filterLog, so it rereads as the log grows.
    const grown = view.narrowed && (!c || c.logLines !== st.lines);
    if ((!covered && (total > 0 || view.narrowed)) || grown) fetchLines();
  }, [first, last, total, chunk, st?.epoch, st?.lines, view, fetchLines]);

  const maybeLoadFull = () => {
    const s = stRef.current;
    if (!s || s.state !== "Tail" || fullRequested.current || !logId.current) return;
    fullRequested.current = true;
    void client.call(P.MLoadFullLog, { id: logId.current }).catch((e) => toast("error", "Loading the full log failed", errText(e)));
  };

  const onScroll = () => {
    const el = scroller.current;
    if (!el) return;
    const atBottom = el.scrollTop + el.clientHeight >= el.scrollHeight - LINE_H * 2;
    if (atBottom !== follow) setFollow(atBottom);
    if (el.scrollTop <= 0) maybeLoadFull();
  };

  const runSearch = async () => {
    const id = logId.current;
    const q = queryRef.current;
    if (!id || !q) {
      setMatches(null);
      return;
    }
    try {
      const res = await client.call<LogSearchResult>(P.MSearchLog, { id, search: { query: q, caseSensitive, regex: false } });
      const r = { ...res, matches: res.matches ?? [] };
      setMatches(r);
      setCur(0);
      if (r.matches.length) void jump(r.matches[0]);
    } catch (e) {
      toast("error", "Log search failed", errText(e));
    }
  };

  // jump centres a log line. In a narrowed list its position comes from core.
  const jump = async (line: number) => {
    setFollow(false);
    const id = logId.current;
    if (!viewRef.current.narrowed || !id) {
      virt.scrollToIndex(line, { align: "center" });
      return;
    }
    const fver = viewRef.current.fver;
    const r = await narrowedIndex(id, line).catch(() => null);
    if (!r || logId.current !== id || viewRef.current.fver !== fver) return;
    setFtotal(r.total);
    scrollTo(r.index, "center");
  };

  const step = (d: number) => {
    if (!matches?.matches.length) return;
    const n = (cur + d + matches.matches.length) % matches.matches.length;
    setCur(n);
    void jump(matches.matches[n]);
  };

  const download = async () => {
    const base = workload ? tab.ref.name : `${tab.ref.name}-${tab.container}`;
    const path = await bridge.saveDialog(`${base}${previous ? "-previous" : ""}.log`);
    if (!path) return;
    try {
      await client.call(P.MDownloadLog, { ref: tab.ref, options: { ...options, follow: false, sources: sourcesOpt(selRef.current) }, path }, 30 * 60_000);
      toast("info", `Saved log to ${path}${workload ? ". Deleted pods are not included: the API no longer serves their logs." : ""}`);
    } catch (e) {
      toast("error", "Download failed", errText(e));
    }
  };

  const pods: LogPod[] = st?.pods ?? [];
  const containers = useMemo(() => [...new Set(pods.flatMap((p) => p.containers ?? []))], [st?.pods]);
  const waitingPods = pods.filter((p) => p.waiting && p.state !== "Gone").length;
  // The source column is as wide as the longest "<short>/<container>", within limits.
  const srcWidth = useMemo(() => {
    let w = 0;
    for (const p of st?.pods ?? []) for (const c of p.containers ?? [""]) w = Math.max(w, p.short.length + 1 + c.length);
    return `${Math.min(MAX_SRC_CH, Math.max(8, w)) + 1}ch`;
  }, [st?.pods]);
  const podErrors = pods.filter((p) => p.error);

  const matchSet = new Set(matches?.matches ?? []);
  const currentMatch = matches?.matches[cur];
  const waiting = st?.state === "Waiting";
  const logs = workload ? "logs" : "log";
  const head = waiting
    ? `Waiting for the container to start${st.waitingReason ? `: ${st.waitingReason}` : ""}. Output appears here once it runs.`
    : st?.state === "Tail" && st.history
      ? `Following every pod. Loading the recent lines of each container: ${st.history.loaded} of ${st.history.total}…`
      : st?.state === "Tail"
        ? `Showing the most recent lines${workload ? " of each pod" : ""}. Scroll above the first line to load the full ${logs}.`
        : st?.state === "Fetching"
          ? `Loading the full ${logs}…`
          : st?.state === "Complete"
            ? st.rotatedNote || `Start of the available ${logs}.`
            : st?.state === "Failed"
              ? `Log failed: ${st.error?.message ?? ""}`
              : "";

  return (
    <div className="log-tab" style={{ display: active ? "flex" : "none" }}>
      <div className="dock-toolbar">
        <span className={`phase phase-${waiting ? "starting" : st?.following ? "running" : "exited"}`} data-testid="log-state">
          {st ? (waiting ? "waiting" : st.following ? "streaming" : st.state) : "opening"}
        </span>
        <span className="muted" data-testid="log-count">
          {view.narrowed ? `${num(ftotal)} of ${num(st?.lines ?? 0)} lines` : `${num(total)} lines`}
        </span>
        <label className="check">
          <input type="checkbox" checked={follow} onChange={(e) => setFollow(e.target.checked)} data-testid="log-follow" /> Follow
        </label>
        <label className="check">
          <input type="checkbox" checked={previous} onChange={(e) => setPrevious(e.target.checked)} /> Previous
        </label>
        <label className="check">
          <input type="checkbox" checked={timestamps} onChange={(e) => setTimestamps(e.target.checked)} /> Timestamps
        </label>
        <span className="spacer" />
        <div className="search">
          <input
            className="dock-search"
            placeholder="Search log, Enter"
            value={query}
            data-testid="log-search"
            onChange={(e) => {
              setQuery(e.target.value);
              if (!e.target.value) setMatches(null);
            }}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                if (matches && matches.matches.length && e.shiftKey) step(-1);
                else if (matches && matches.matches.length && !e.shiftKey && matches.epoch === st?.epoch) step(1);
                else void runSearch();
              }
            }}
          />
          <button className={caseSensitive ? "tog tog-on" : "tog"} onClick={() => setCaseSensitive(!caseSensitive)} title="Case sensitive">
            Aa
          </button>
        </div>
        {matches && (
          <span className="muted" data-testid="log-matches">
            {matches.matches.length ? `${cur + 1}/${num(matches.matches.length)}${matches.truncated ? "+" : ""}` : "no matches"}
          </span>
        )}
        <button onClick={() => step(-1)} disabled={!matches?.matches.length}>
          ↑
        </button>
        <button onClick={() => step(1)} disabled={!matches?.matches.length}>
          ↓
        </button>
        <button onClick={() => void download()} title={workload ? "Download the full logs of the current pods; deleted pods are not included" : undefined}>
          Download
        </button>
      </div>
      {workload && (
        <div className="log-pods" data-testid="log-pods">
          <span className="log-pods-label" data-testid="log-pods-count">
            Pods {pods.length}
            {waitingPods > 0 ? `, ${waitingPods} waiting` : ""}
          </span>
          {pods.map((p) => {
            const on = sel.pods.includes(p.name);
            return (
              <button
                key={p.name}
                className={`lpod ${on ? "lpod-on" : ""} ${sel.pods.length && !on ? "lpod-off" : ""}`}
                onClick={() => applySel({ ...sel, pods: toggled(sel.pods, p.name) })}
                title={`${p.name}: show only the picked pods`}
                data-testid="log-pod"
                data-pod={p.name}
                data-state={p.state}
              >
                <span className="lpod-name" style={{ color: colorFor(p.name) }}>
                  {p.short}
                </span>
                <span className={`lpod-state lpod-${POD_STATE[p.state] ?? "done"}`}>{POD_STATE[p.state] ?? p.state}</span>
                {p.waiting && <span className="lpod-wait">{p.waiting}</span>}
                {p.error && <span className="lpod-err">error</span>}
              </button>
            );
          })}
          {containers.length > 1 && (
            <>
              <span className="log-pods-label">Containers</span>
              {containers.map((c) => {
                const on = sel.containers.includes(c);
                return (
                  <button
                    key={c}
                    className={`lpod ${on ? "lpod-on" : ""} ${sel.containers.length && !on ? "lpod-off" : ""}`}
                    onClick={() => applySel({ ...sel, containers: toggled(sel.containers, c) })}
                    data-testid="log-container"
                    data-container={c}
                  >
                    {c}
                  </button>
                );
              })}
            </>
          )}
          {!selEmpty(sel) && (
            <button className="btn-small" onClick={() => applySel(NO_SEL)} data-testid="log-sources-clear">
              show all
            </button>
          )}
        </div>
      )}
      {openErr && <div className="banner banner-error">{openErr}</div>}
      {st?.error && st.state !== "Failed" && <div className="banner banner-error">{st.error.message}</div>}
      {podErrors.length > 0 && (
        <div className="banner banner-error" data-testid="log-pod-errors">
          {podErrors.slice(0, MAX_POD_ERRORS).map((p) => (
            <div key={p.name}>
              <span className="mono">{p.name}</span>: {p.error!.message}
            </div>
          ))}
          {podErrors.length > MAX_POD_ERRORS && <div>and {podErrors.length - MAX_POD_ERRORS} more pods with errors</div>}
        </div>
      )}
      {st?.diskWarning && <div className="banner banner-warn">{st.diskWarning}</div>}
      <div
        className="log-scroll"
        ref={scroller}
        onScroll={onScroll}
        onWheel={(e) => e.deltaY < 0 && (scroller.current?.scrollTop ?? 1) <= 0 && maybeLoadFull()}
        data-testid="log-lines"
      >
        <div style={{ height: virt.getTotalSize(), position: "relative", minWidth: "100%" }}>
          <div className={`log-head ${st?.state === "Complete" && st.rotatedNote ? "log-head-rotated" : ""} ${waiting ? "log-head-waiting" : ""}`} style={{ height: HEAD_H }} data-testid="log-head">
            {head}
          </div>
          {items.map((it) => {
            const j = it.index - (vc?.offset ?? 0);
            const text = vc?.lines[j];
            const n = lineAt(it.index);
            const src = vc?.src?.[j];
            return (
              <div
                key={it.index}
                className={`logline ${n !== undefined && matchSet.has(n) ? "logline-match" : ""} ${n !== undefined && currentMatch === n ? "logline-cur" : ""}`}
                style={{ transform: `translateY(${it.start}px)` }}
              >
                <span className="lineno">{n !== undefined ? n + 1 : ""}</span>
                {workload && (
                  <span className="logsrc" style={{ width: srcWidth, color: src ? colorFor(src.pod) : undefined }} data-testid="log-src">
                    {src ? `${src.short}/${src.container}` : ""}
                  </span>
                )}
                <span className="linetext">{text ? <LogText text={text} /> : ""}</span>
              </div>
            );
          })}
        </div>
      </div>
    </div>
  );
}
