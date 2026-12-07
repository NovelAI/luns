import { useEffect, useRef, useState } from "react";
import * as P from "../api/protocol";
import type { ViewStatus, Window } from "../api/types";
import { highlightFor, tint } from "../lib/format";
import { client, errText } from "../lib/rpc";
import { useStore } from "../lib/store";
import { keepNewest, seqGate } from "../lib/seq";

// useNamespaceNames lists a context's namespaces through a temporary view while active.
function useNamespaceNames(context: string, active: boolean): { names: string[]; note: string } {
  const conn = useStore((s) => s.conn);
  const [names, setNames] = useState<string[]>([]);
  const [note, setNote] = useState("loading namespaces");
  useEffect(() => {
    if (!active || conn !== "open") return;
    let id: string | null = null;
    let closed = false;
    const read = () => {
      if (!id) return;
      void client.call<Window>(P.MWindow, { id, offset: 0, limit: 5000 }).then(
        (w) => {
          if (closed) return;
          setNames((w.rows ?? []).map((r) => r.ref.name));
          setNote(w.total > 5000 ? `showing 5,000 of ${w.total}` : "");
        },
        () => {},
      );
    };
    const onStatus = (st: ViewStatus) => {
      if (st.state === "Synced" || st.state === "Stale") read();
      else if (st.state === "Failed") setNote(st.error ? `cannot list namespaces: ${st.error.message}` : "cannot list namespaces");
      else if (st.state === "Loading") setNote(`loading namespaces: ${st.progress.loaded}`);
    };
    const early = new Map<string, ViewStatus>();
    const newer = seqGate();
    const off1 = client.on("viewStatus", (ev) => {
      const st = ev.viewStatus!;
      if (id === null) keepNewest(early, st);
      else if (st.id === id && newer(st.seq)) onStatus(st);
    });
    const off2 = client.on("viewChanged", (ev) => ev.viewChanged!.id === id && read());
    client
      .call<string>(P.MOpenView, {
        spec: { context, gvr: { group: "", version: "v1", resource: "namespaces" }, sort: { column: "Name", desc: false }, search: { query: "", caseSensitive: false, regex: false } },
      })
      .then((v) => {
        if (closed) {
          void client.call(P.MCloseView, { id: v }).catch(() => {});
          return;
        }
        id = v;
        const st = early.get(v);
        if (st && newer(st.seq)) onStatus(st);
      })
      .catch((e) => setNote(errText(e)));
    return () => {
      closed = true;
      off1();
      off2();
      if (id) void client.call(P.MCloseView, { id }).catch(() => {});
    };
  }, [context, active, conn]);
  return { names, note };
}

export function NamespaceFilter({ context, selected, onChange }: { context: string; selected: string[]; onChange: (ns: string[]) => void }) {
  const [open, setOpen] = useState(false);
  const [filter, setFilter] = useState("");
  const cfg = useStore((s) => s.config?.config);
  const { names, note } = useNamespaceNames(context, open);
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const h = (e: MouseEvent) => {
      if (box.current && !box.current.contains(e.target as Node)) setOpen(false);
    };
    window.addEventListener("mousedown", h);
    return () => window.removeEventListener("mousedown", h);
  }, [open]);
  const accessible = cfg?.accessibleNamespaces?.[context] ?? [];
  const all = [...new Set([...names, ...accessible, ...selected])].sort();
  const shown = all.filter((n) => n.includes(filter));
  const toggle = (n: string) => onChange(selected.includes(n) ? selected.filter((x) => x !== n) : [...selected, n]);
  return (
    <div className="nsfilter" ref={box}>
      <button className={selected.length ? "btn-on" : ""} onClick={() => setOpen(!open)} data-testid="ns-filter">
        Namespaces: {selected.length === 0 ? "all" : selected.length} ▾
      </button>
      {selected.map((n) => {
        const hl = highlightFor(cfg, context, n);
        return (
          <span key={n} className="chip" style={hl ? { background: tint(hl.color, 30), borderColor: hl.color } : undefined}>
            <span className="mono">{n}</span>
            <button className="chip-x" onClick={() => toggle(n)} title="Remove">
              ×
            </button>
          </span>
        );
      })}
      {open && (
        <div className="popover nspop">
          <input
            autoFocus
            placeholder="Filter or type a namespace, Enter adds it"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && filter && !selected.includes(filter)) {
                onChange([...selected, filter]);
                setFilter("");
              }
            }}
          />
          <div className="nspop-actions">
            <button onClick={() => onChange([])}>All namespaces</button>
            {note && <span className="muted">{note}</span>}
          </div>
          <div className="nspop-list">
            {shown.map((n) => {
              const hl = highlightFor(cfg, context, n);
              return (
                <label key={n} className="nspop-item" style={hl ? { background: tint(hl.color, 22), boxShadow: `inset 3px 0 0 ${hl.color}` } : undefined}>
                  <input type="checkbox" checked={selected.includes(n)} onChange={() => toggle(n)} />
                  <span className="mono">{n}</span>
                  {hl?.protected && <span className="tag-protected">protected</span>}
                </label>
              );
            })}
          </div>
        </div>
      )}
    </div>
  );
}
