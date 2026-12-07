import { useVirtualizer } from "@tanstack/react-virtual";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import type { Column, ObjectRef, Row, SortSpec } from "../api/types";
import { tint } from "../lib/format";
import { CellView } from "./Cells";

export const ROW_H = 22;

// isNumeric marks columns whose cells are right-aligned: plain numbers and quantities such as CPU usage.
const isNumeric = (c: Column) => c.kind === "Number" || c.kind === "Quantity";

export interface VisibleColumn {
  col: Column;
  // Index of the column in the row's cells.
  index: number;
  width: number;
}

export interface TableProps {
  columns: VisibleColumn[];
  total: number;
  rowAt: (i: number) => Row | undefined;
  // sort is the sort in effect; default marks the kind's default sort.
  sort: SortSpec;
  onSort: (col: string) => void;
  onResize: (col: string, width: number) => void;
  // onMove moves a column before another visible column, or to the end for null.
  onMove: (col: string, before: string | null) => void;
  onHeaderMenu: (x: number, y: number) => void;
  selectedKey: string | null;
  selectedIndex: number;
  onSelect: (i: number, row: Row) => void;
  onLink: (ref: ObjectRef) => void;
  // onRowMenu opens a row's context menu.
  onRowMenu?: (i: number, row: Row, x: number, y: number) => void;
  onRange: (start: number, end: number) => void;
  initialScroll: number;
  onScrollSave: (top: number) => void;
}

export function Table(p: TableProps) {
  const scroller = useRef<HTMLDivElement>(null);
  const [drag, setDrag] = useState<{ col: string; width: number } | null>(null);
  // move is a header being dragged to a new position; at is the index it would land before.
  const [move, setMove] = useState<{ col: string; at: number; x: number } | null>(null);
  const thead = useRef<HTMLDivElement>(null);
  const virt = useVirtualizer({
    count: p.total,
    getScrollElement: () => scroller.current,
    estimateSize: () => ROW_H,
    overscan: 30,
    initialOffset: p.initialScroll,
  });
  const items = virt.getVirtualItems();
  const first = items[0]?.index ?? 0;
  const last = items[items.length - 1]?.index ?? 0;

  const onRange = p.onRange;
  useEffect(() => {
    onRange(first, last + 1);
  }, [first, last, p.total, onRange]);

  const prevSel = useRef(p.selectedIndex);
  useLayoutEffect(() => {
    if (prevSel.current !== p.selectedIndex && p.selectedIndex >= 0 && p.selectedIndex < p.total) {
      virt.scrollToIndex(p.selectedIndex, { align: "auto" });
    }
    prevSel.current = p.selectedIndex;
  }, [p.selectedIndex, p.total, virt]);

  const widths = p.columns.map((c) => (drag && drag.col === c.col.name ? drag.width : c.width));
  const totalWidth = widths.reduce((a, b) => a + b, 0);

  const startResize = (e: React.MouseEvent, col: string, start: number) => {
    e.preventDefault();
    e.stopPropagation();
    const x0 = e.clientX;
    let w = start;
    const move = (ev: MouseEvent) => {
      w = Math.max(40, start + ev.clientX - x0);
      setDrag({ col, width: w });
    };
    const up = () => {
      window.removeEventListener("mousemove", move);
      window.removeEventListener("mouseup", up);
      setDrag(null);
      p.onResize(col, w);
    };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  };

  // autoFit sets a column to the width of its widest content among the header and the rendered
  // rows. Rows outside the virtualized window are not measured.
  const autoFit = (i: number, col: string) => {
    // A range measures inline content at its natural width, also where the cell clips it.
    const contentWidth = (el: Element) => {
      const r = document.createRange();
      r.selectNodeContents(el);
      return r.getBoundingClientRect().width;
    };
    const th = thead.current?.querySelector<HTMLElement>(`.th[data-col="${CSS.escape(col)}"]`);
    // The header is a flex row; the absolute resize grip spans its whole width and is skipped.
    const parts = Array.from(th?.children ?? []).filter((el) => !el.classList.contains("th-resize"));
    const left = Math.min(...parts.map((el) => el.getBoundingClientRect().left));
    const right = Math.max(...parts.map((el) => el.getBoundingClientRect().right));
    // 16px of padding, plus the header's 1px right border.
    let w = parts.length ? right - left + 17 : 0;
    for (const tr of Array.from(scroller.current?.querySelectorAll(".tr[data-key]") ?? [])) {
      const td = tr.children[i];
      if (td) w = Math.max(w, contentWidth(td) + 16);
    }
    // One pixel of slack keeps subpixel text from ellipsizing.
    p.onResize(col, Math.min(1000, Math.max(40, Math.ceil(w) + 1)));
  };

  // A header press sorts on release, or moves the column once the mouse travels a few pixels.
  const startHeader = (e: React.MouseEvent, col: string) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const x0 = e.clientX;
    let moving = false;
    let at = -1;
    const dropIndex = (x: number) => {
      const cells = Array.from(thead.current?.querySelectorAll<HTMLElement>(".th") ?? []);
      for (let i = 0; i < cells.length; i++) {
        const r = cells[i].getBoundingClientRect();
        if (x < r.left + r.width / 2) return i;
      }
      return cells.length;
    };
    const mv = (ev: MouseEvent) => {
      if (!moving && Math.abs(ev.clientX - x0) < 5) return;
      moving = true;
      at = dropIndex(ev.clientX);
      const host = thead.current?.getBoundingClientRect();
      const cells = Array.from(thead.current?.querySelectorAll<HTMLElement>(".th") ?? []);
      const edge = at < cells.length ? cells[at].getBoundingClientRect().left : (cells[cells.length - 1]?.getBoundingClientRect().right ?? 0);
      setMove({ col, at, x: edge - (host?.left ?? 0) });
    };
    const up = () => {
      window.removeEventListener("mousemove", mv);
      window.removeEventListener("mouseup", up);
      setMove(null);
      if (!moving) {
        p.onSort(col);
        return;
      }
      const names = p.columns.map((c) => c.col.name);
      const from = names.indexOf(col);
      if (at === from || at === from + 1) return;
      p.onMove(col, at < names.length ? names[at] : null);
    };
    window.addEventListener("mousemove", mv);
    window.addEventListener("mouseup", up);
  };

  return (
    <div
      className="table-scroll"
      ref={scroller}
      data-testid="table"
      onScroll={(e) => p.onScrollSave((e.target as HTMLDivElement).scrollTop)}
    >
      <div
        className="thead"
        ref={thead}
        style={{ width: totalWidth }}
        data-testid="thead"
        onContextMenu={(e) => {
          e.preventDefault();
          p.onHeaderMenu(e.clientX, e.clientY);
        }}
      >
        {p.columns.map((c, i) => {
          const sorted = p.sort.column === c.col.name;
          return (
            <div
              key={c.col.name}
              className={`th ${sorted ? "th-sorted" : ""} ${isNumeric(c.col) ? "th-num" : ""} ${move?.col === c.col.name ? "th-moving" : ""}`}
              style={{ width: widths[i] }}
              data-col={c.col.name}
              title={sorted && p.sort.default ? "Default sort. Click to reverse, right-click for columns." : undefined}
              onMouseDown={(e) => startHeader(e, c.col.name)}
            >
              <span className="th-label">{c.col.name}</span>
              {sorted && <span className={`th-arrow ${p.sort.default ? "th-arrow-default" : ""}`} data-testid="sort-marker">{p.sort.desc ? "▼" : "▲"}</span>}
              <span
                className="th-resize"
                title="Drag to resize, double-click to fit the content"
                data-testid="col-resize"
                onMouseDown={(e) => startResize(e, c.col.name, widths[i])}
                onDoubleClick={(e) => {
                  e.stopPropagation();
                  autoFit(i, c.col.name);
                }}
              />
            </div>
          );
        })}
        {move && <div className="th-drop" style={{ left: move.x }} />}
      </div>
      <div className="tbody" style={{ height: virt.getTotalSize(), width: totalWidth }}>
        {items.map((it) => {
          const row = p.rowAt(it.index);
          const sel = row ? row.key === p.selectedKey : false;
          const hl = row?.highlight;
          return (
            <div
              key={it.index}
              className={`tr ${sel ? "tr-sel" : ""} ${it.index % 2 ? "tr-odd" : ""}`}
              data-key={row?.key}
              data-name={row?.ref.name}
              style={{
                transform: `translateY(${it.start}px)`,
                width: totalWidth,
                background: hl && !sel ? tint(hl.color, 16) : undefined,
                boxShadow: hl ? `inset 3px 0 0 ${hl.color}` : undefined,
              }}
              onClick={() => row && p.onSelect(it.index, row)}
              onContextMenu={(e) => {
                if (!row || !p.onRowMenu) return;
                e.preventDefault();
                p.onRowMenu(it.index, row, e.clientX, e.clientY);
              }}
            >
              {row
                ? p.columns.map((c, i) => (
                    <div key={c.col.name} className={`td ${isNumeric(c.col) ? "td-num" : ""}`} style={{ width: widths[i] }}>
                      <CellView cell={row.cells[c.index] ?? { k: "Text" }} name={c.index === 0} onLink={p.onLink} />
                    </div>
                  ))
                : <div className="td muted">…</div>}
            </div>
          );
        })}
      </div>
    </div>
  );
}
