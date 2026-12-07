import { useEffect, useState } from "react";
import * as P from "../api/protocol";
import type { Column, Error as CoreError, Row, ViewSpec, ViewStatus, Window } from "../api/types";
import { client, errText } from "./rpc";
import { useStore } from "./store";
import { keepNewest, seqGate } from "./seq";

export interface RowsHandle {
  rows: Row[];
  columns: Column[];
  total: number;
  state: string;
  error?: CoreError;
}

// useRows opens a core view for a small list, such as a detail panel's child objects,
// and reads its first rows whenever it changes. A null spec opens nothing.
export function useRows(spec: ViewSpec | null, limit = 200): RowsHandle {
  const conn = useStore((s) => s.conn);
  const gen = useStore((s) => s.gen);
  const [h, setH] = useState<RowsHandle>({ rows: [], columns: [], total: 0, state: "Opening" });
  const key = spec ? JSON.stringify(spec) : "";
  useEffect(() => {
    if (!spec || conn !== "open") return;
    let id: string | null = null;
    let closed = false;
    let columns: Column[] = [];
    let readable = false;
    const read = () => {
      if (!id || !readable) return;
      const v = id;
      void client.call<Window>(P.MWindow, { id: v, offset: 0, limit }).then(
        (w) => !closed && setH((cur) => ({ ...cur, rows: w.rows ?? [], total: w.total, columns })),
        () => {},
      );
    };
    const onStatus = (st: ViewStatus) => {
      columns = st.columns ?? columns;
      readable = st.state === "Synced" || st.state === "Stale";
      setH((cur) => ({ ...cur, state: st.state, error: st.error, columns }));
      read();
    };
    const early = new Map<string, ViewStatus>();
    const newer = seqGate();
    const offS = client.on("viewStatus", (ev) => {
      const st = ev.viewStatus!;
      if (id === null) keepNewest(early, st);
      else if (st.id === id && newer(st.seq)) onStatus(st);
    });
    const offC = client.on("viewChanged", (ev) => ev.viewChanged!.id === id && read());
    setH({ rows: [], columns: [], total: 0, state: "Opening" });
    client.call<string>(P.MOpenView, { spec }).then(
      (v) => {
        if (closed) {
          void client.call(P.MCloseView, { id: v }).catch(() => {});
          return;
        }
        id = v;
        const st = early.get(v);
        if (st && newer(st.seq)) onStatus(st);
        void client.call<ViewStatus>(P.MViewStatus, { id: v }).then((s) => !closed && newer(s.seq) && onStatus(s), () => {});
      },
      (e) => !closed && setH((cur) => ({ ...cur, state: "Failed", error: { kind: "", message: errText(e) } })),
    );
    return () => {
      closed = true;
      offS();
      offC();
      if (id) void client.call(P.MCloseView, { id }).catch(() => {});
    };
    // spec is captured by key.
  }, [key, conn, gen, limit]);
  return h;
}
