import { useCallback, useEffect, useRef, useState } from "react";
import * as P from "../api/protocol";
import type { Row, ViewSpec, ViewStatus, Window } from "../api/types";
import { gvrKey } from "./format";
import { client, errText, RpcError } from "./rpc";
import { useStore, type Tab } from "./store";
import { keepNewest, seqGate } from "./seq";

export interface ViewHandle {
  status: ViewStatus | null;
  total: number;
  rowAt: (i: number) => Row | undefined;
  setRange: (start: number, end: number) => void;
  openError: string | null;
  searchError: string | null;
  hasRows: boolean;
  windowRows: Row[];
}

function specOf(t: Tab): ViewSpec {
  return { context: t.context, gvr: t.gvr, namespaces: t.namespaces, sort: t.sort, search: t.search };
}

// useView opens a core view for a tab, keeps it in sync with the tab's filters,
// and reads only the visible range of rows. It reopens after a reconnect.
export function useView(tab: Tab): ViewHandle {
  const gen = useStore((s) => s.gen);
  const conn = useStore((s) => s.conn);
  const [status, setStatus] = useState<ViewStatus | null>(null);
  const [win, setWin] = useState<Window | null>(null);
  const [total, setTotal] = useState(0);
  const [openError, setOpenError] = useState<string | null>(null);
  const [searchError, setSearchError] = useState<string | null>(null);
  const vid = useRef<string | null>(null);
  const range = useRef({ start: 0, end: 80 });
  const fetching = useRef({ inflight: false, dirty: false });
  const specRef = useRef(specOf(tab));
  specRef.current = specOf(tab);
  const statusRef = useRef<ViewStatus | null>(null);
  statusRef.current = status;

  const fetchWindow = useCallback(() => {
    const id = vid.current;
    const st = statusRef.current;
    if (!id || !st || st.state === "Loading" || st.state === "Connecting" || st.state === "AuthWaiting") return;
    const f = fetching.current;
    if (f.inflight) {
      f.dirty = true;
      return;
    }
    f.inflight = true;
    const start = Math.max(0, range.current.start - 40);
    const limit = range.current.end - start + 40;
    client
      .call<Window>(P.MWindow, { id, offset: start, limit })
      .then((w) => {
        if (vid.current !== id) return;
        // Go encodes empty slices as null.
        setWin({ ...w, rows: w.rows ?? [] });
        setTotal(w.total);
      })
      .catch(() => {})
      .finally(() => {
        f.inflight = false;
        if (f.dirty) {
          f.dirty = false;
          fetchWindow();
        }
      });
  }, []);

  const key = `${tab.context}|${gvrKey(tab.gvr)}`;
  useEffect(() => {
    if (conn !== "open") return;
    let closed = false;
    let id: string | null = null;
    const early = new Map<string, ViewStatus>();
    const newer = seqGate();
    setStatus(null);
    setWin(null);
    setTotal(0);
    setOpenError(null);
    const offS = client.on("viewStatus", (ev) => {
      const st = ev.viewStatus!;
      if (id === null) keepNewest(early, st);
      else if (st.id === id && newer(st.seq)) setStatus(st);
    });
    const offC = client.on("viewChanged", (ev) => {
      const c = ev.viewChanged!;
      if (c.id !== id) return;
      setTotal(c.total);
      fetchWindow();
    });
    client
      .call<string>(P.MOpenView, { spec: specRef.current })
      .then((v) => {
        if (closed) {
          void client.call(P.MCloseView, { id: v }).catch(() => {});
          return;
        }
        id = v;
        vid.current = v;
        const st = early.get(v);
        if (st && newer(st.seq)) setStatus(st);
        void client.call<ViewStatus>(P.MViewStatus, { id: v }).then((s) => !closed && newer(s.seq) && setStatus(s), () => {});
      })
      .catch((e) => {
        if (!closed) setOpenError(errText(e));
      });
    return () => {
      closed = true;
      offS();
      offC();
      vid.current = null;
      if (id) void client.call(P.MCloseView, { id }).catch(() => {});
    };
  }, [conn, gen, key, fetchWindow]);

  // Fetch rows when the view becomes readable.
  const state = status?.state;
  useEffect(() => {
    if (state === "Synced" || state === "Stale" || state === "Failed") fetchWindow();
  }, [state, fetchWindow]);

  // Push filter, search, and sort changes to core. Search typing is debounced.
  const filterKey = JSON.stringify([tab.namespaces, tab.sort, tab.search]);
  const firstFilter = useRef(true);
  useEffect(() => {
    if (firstFilter.current) {
      firstFilter.current = false;
      return;
    }
    const t = setTimeout(() => {
      const id = vid.current;
      if (!id) return;
      client
        .call(P.MUpdateView, { id, spec: specRef.current })
        .then(() => setSearchError(null))
        .catch((e) => setSearchError(e instanceof RpcError ? e.message : errText(e)));
    }, 180);
    return () => clearTimeout(t);
  }, [filterKey]);

  const setRange = useCallback(
    (start: number, end: number) => {
      range.current = { start, end };
      const w = win;
      const covered = w && start >= w.offset && Math.min(end, w.total) <= w.offset + w.rows.length;
      if (!covered) fetchWindow();
    },
    [win, fetchWindow],
  );

  const rowAt = useCallback(
    (i: number) => {
      if (!win) return undefined;
      return win.rows[i - win.offset];
    },
    [win],
  );

  const readable = state === "Synced" || state === "Stale" || (state === "Failed" && total > 0);
  return { status, total: readable ? total : 0, rowAt, setRange, openError, searchError, hasRows: readable, windowRows: readable ? (win?.rows ?? []) : [] };
}
