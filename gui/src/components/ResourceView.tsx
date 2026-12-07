import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { Column, ObjectRef, Row, SortSpec } from "../api/types";
import type { ColumnLayout } from "../lib/bridge";
import { createFromYaml, hasLogs, openRowLogs } from "../lib/actions";
import { gvrKey, num } from "../lib/format";
import { isNamespace, kindLabel } from "../lib/kinds";
import { setState, updateTab, useStore, type Tab } from "../lib/store";
import { useView } from "../lib/useView";
import { DetailPanel } from "./DetailPanel";
import { ContextMenu, MenuCheck, MenuItem, MenuSep } from "./Menu";
import { NamespaceFilter } from "./NamespaceFilter";
import { AuthPanel, FailedPanel, ProgressPanel, StaleBanner } from "./StatePanels";
import { Table, type VisibleColumn } from "./Table";

function defaultWidth(name: string, chars?: number): number {
  if (name === "Name") return 280;
  return Math.max(56, Math.min(480, (chars ?? 12) * 7 + 18));
}

// orderColumns applies a saved layout's order. Columns the layout does not name follow in their natural order.
export function orderColumns(cols: Column[], layout?: ColumnLayout): { col: Column; index: number }[] {
  const all = cols.map((col, index) => ({ col, index }));
  if (!layout?.order.length) return all;
  const pos = new Map(layout.order.map((n, i) => [n, i]));
  const known = all.filter((c) => pos.has(c.col.name)).sort((a, b) => pos.get(a.col.name)! - pos.get(b.col.name)!);
  return [...known, ...all.filter((c) => !pos.has(c.col.name))];
}

// nextSort cycles a header through ascending, descending, and the kind's default sort.
// The defaulted column itself goes from the default to its reverse and back.
function nextSort(eff: SortSpec, col: string): SortSpec {
  if (eff.column !== col) return { column: col, desc: false };
  if (eff.default) return { column: col, desc: !eff.desc };
  if (!eff.desc) return { column: col, desc: true };
  return { column: "", desc: false };
}

function isTyping(e: KeyboardEvent): boolean {
  const t = e.target as HTMLElement | null;
  if (!t) return false;
  return t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT" || t.isContentEditable || !!t.closest(".monaco-editor, .xterm");
}

export function ResourceView({ tab }: { tab: Tab }) {
  const view = useView(tab);
  const ctx = useStore((s) => s.contexts.find((c) => c.name === tab.context));
  const kinds = useStore((s) => s.resources[tab.context]?.list);
  const widthsKey = gvrKey(tab.gvr);
  const savedWidths = useStore((s) => s.columnWidths[widthsKey]);
  const layout = useStore((s) => s.columnLayout[widthsKey]);
  const [menu, setMenu] = useState<{ x: number; y: number } | null>(null);
  const [rowMenu, setRowMenu] = useState<{ x: number; y: number; row: Row } | null>(null);
  const detailWidth = useStore((s) => s.detailWidth);
  const dialogsOpen = useStore((s) => s.dialogs.length > 0);
  const kind = kinds?.find((k) => gvrKey(k.gvr) === widthsKey);
  const label = kindLabel(tab.gvr, kind?.kind);
  const st = view.status;
  const searchInput = useRef<HTMLInputElement>(null);

  const ordered = useMemo(() => orderColumns(st?.columns ?? [], layout), [st?.columns, layout]);
  const columns: VisibleColumn[] = useMemo(
    () =>
      ordered
        .filter((c) => c.col.name === "Name" || !layout?.hidden.includes(c.col.name))
        .map((c) => ({ ...c, width: savedWidths?.[c.col.name] ?? defaultWidth(c.col.name, c.col.width) })),
    [ordered, layout, savedWidths],
  );
  const setLayout = useCallback(
    (fn: (l: ColumnLayout) => ColumnLayout | null) =>
      setState((s) => {
        const next = { ...s.columnLayout };
        const l = fn(next[widthsKey] ?? { order: [], hidden: [] });
        if (l) next[widthsKey] = l;
        else delete next[widthsKey];
        return { columnLayout: next };
      }),
    [widthsKey],
  );
  const onMove = useCallback(
    (col: string, before: string | null) => {
      const names = ordered.map((c) => c.col.name).filter((n) => n !== col);
      const at = before === null ? names.length : names.indexOf(before);
      names.splice(at < 0 ? names.length : at, 0, col);
      setLayout((l) => ({ ...l, order: names }));
    },
    [ordered, setLayout],
  );
  const toggleColumn = (name: string, show: boolean) =>
    setLayout((l) => ({ ...l, hidden: show ? l.hidden.filter((n) => n !== name) : [...l.hidden.filter((n) => n !== name), name] }));
  const resetColumns = () => {
    setLayout(() => null);
    setState((s) => {
      const w = { ...s.columnWidths };
      delete w[widthsKey];
      return { columnWidths: w };
    });
  };
  const closeMenu = useCallback(() => setMenu(null), []);
  // The sort in effect: the tab's explicit sort at once, else the default that core reports.
  const effSort: SortSpec = tab.sort.column ? { ...tab.sort, default: false } : st?.sort?.default ? st.sort : { column: "", desc: false, default: true };

  // The view's columns go with the row, so the detail shows the row's fields at once.
  const columnsRef = useRef<Column[] | undefined>(undefined);
  columnsRef.current = st?.columns;
  const openDetail = useCallback(
    (ref: ObjectRef, row?: Row) => updateTab(tab.id, { detail: { ref, row, columns: row ? columnsRef.current : undefined }, detailBack: [] }),
    [tab.id],
  );
  const onLink = useCallback(
    (ref: ObjectRef) => {
      if (isNamespace(ref.gvr) && !isNamespace(tab.gvr)) {
        updateTab(tab.id, (t) => ({ namespaces: t.namespaces.includes(ref.name) ? t.namespaces : [...t.namespaces, ref.name] }));
      } else openDetail(ref);
    },
    [tab.id, tab.gvr, openDetail],
  );
  const onSelect = useCallback(
    (i: number, row: Row) => {
      updateTab(tab.id, { selected: i, selectedKey: row.key });
      openDetail(row.ref, row);
    },
    [tab.id, openDetail],
  );

  // Keep the detail panel's row snapshot current for container states.
  const detailKey = tab.detail?.row?.key;
  const rowAt = view.rowAt;
  const windowRows = view.windowRows;
  useEffect(() => {
    if (!detailKey) return;
    const r = windowRows.find((x) => x.key === detailKey);
    if (r && JSON.stringify(r.cells) !== JSON.stringify(tab.detail?.row?.cells)) {
      updateTab(tab.id, (t) => (t.detail ? { detail: { ...t.detail, row: r } } : {}));
    }
  }, [windowRows, detailKey, tab.id, tab.detail?.row?.cells]);

  // Keyboard: "/" search, j/k move, Enter opens.
  const total = view.total;
  useEffect(() => {
    const h = (e: KeyboardEvent) => {
      if (dialogsOpen || isTyping(e) || e.metaKey || e.ctrlKey || e.altKey) return;
      if (e.key === "/") {
        e.preventDefault();
        searchInput.current?.focus();
        searchInput.current?.select();
      } else if (e.key === "j" || e.key === "k" || e.key === "ArrowDown" || e.key === "ArrowUp") {
        if (total === 0) return;
        e.preventDefault();
        const d = e.key === "j" || e.key === "ArrowDown" ? 1 : -1;
        const i = Math.max(0, Math.min(total - 1, tab.selected + d));
        updateTab(tab.id, { selected: i, selectedKey: rowAt(i)?.key ?? null });
      } else if (e.key === "Enter") {
        const r = rowAt(tab.selected);
        if (r) openDetail(r.ref, r);
      } else if (e.key === "l") {
        const r = rowAt(tab.selected);
        if (r && hasLogs(r.ref)) openRowLogs(r);
      }
    };
    window.addEventListener("keydown", h);
    return () => window.removeEventListener("keydown", h);
  }, [dialogsOpen, total, tab.id, tab.selected, rowAt, openDetail]);

  const setSearch = (patch: Partial<Tab["search"]>) => updateTab(tab.id, (t) => ({ search: { ...t.search, ...patch } }));
  const onSort = useCallback((col: string) => updateTab(tab.id, { sort: nextSort(effSort, col) }), [tab.id, effSort.column, effSort.desc, effSort.default]);
  const onHeaderMenu = useCallback((x: number, y: number) => setMenu({ x, y }), []);
  const onRowMenu = useCallback(
    (i: number, row: Row, x: number, y: number) => {
      if (!hasLogs(row.ref)) return;
      updateTab(tab.id, { selected: i, selectedKey: row.key });
      setRowMenu({ x, y, row });
    },
    [tab.id],
  );
  const closeRowMenu = useCallback(() => setRowMenu(null), []);
  const onResize = useCallback(
    (col: string, w: number) => setState((s) => ({ columnWidths: { ...s.columnWidths, [widthsKey]: { ...s.columnWidths[widthsKey], [col]: Math.round(w) } } })),
    [widthsKey],
  );
  const onScrollSave = useCallback((top: number) => updateTab(tab.id, { scrollTop: top }), [tab.id]);

  let body: React.ReactNode;
  const state = st?.state;
  if (view.openError) body = <FailedPanel title={`Could not open ${label}`} error={{ kind: "", message: view.openError }} />;
  else if (!st) body = <div className="state-panel muted">Opening {label}…</div>;
  else if (state === "Connecting") {
    if (ctx?.state === "Failed") body = <FailedPanel title={`Cannot connect to ${tab.context}`} error={ctx.error} ctx={ctx} />;
    else if (ctx?.state === "AuthWaiting") body = <AuthPanel ctx={ctx} />;
    else body = <div className="state-panel" data-testid="connecting">Connecting to {tab.context}… ({ctx?.state ?? "unknown"})</div>;
  } else if (state === "AuthWaiting") body = ctx ? <AuthPanel ctx={ctx} /> : <div className="state-panel">Authenticating…</div>;
  else if (state === "Loading") body = <ProgressPanel label={label.toLowerCase()} progress={st.progress} />;
  else if (state === "Failed" && !view.hasRows) body = <FailedPanel title={`Listing ${label.toLowerCase()} failed`} error={st.error} ctx={ctx} />;
  else if (view.total === 0) body = <div className="state-panel muted" data-testid="empty">No {label.toLowerCase()} found{tab.namespaces.length || tab.search.query ? " matching the filters" : ""}.</div>;
  else
    body = (
      <Table
        columns={columns}
        total={view.total}
        rowAt={view.rowAt}
        sort={effSort}
        onSort={onSort}
        onResize={onResize}
        onMove={onMove}
        onHeaderMenu={onHeaderMenu}
        selectedKey={tab.selectedKey}
        selectedIndex={tab.selected}
        onSelect={onSelect}
        onLink={onLink}
        onRowMenu={onRowMenu}
        onRange={view.setRange}
        initialScroll={tab.scrollTop}
        onScrollSave={onScrollSave}
      />
    );

  return (
    <div className="resview">
      <div className="resmain">
        <div className="toolbar">
          <span className="res-title">{label}</span>
          <span className="res-count" data-testid="row-count" data-state={state ?? "none"}>
            {view.hasRows ? `${num(view.total)} items` : state ?? ""}
          </span>
          {kind?.namespaced !== false && <NamespaceFilter context={tab.context} selected={tab.namespaces} onChange={(ns) => updateTab(tab.id, { namespaces: ns })} />}
          <span className="spacer" />
          <div className={`search ${view.searchError ? "search-err" : ""}`}>
            <input
              ref={searchInput}
              data-testid="search"
              placeholder="Search  /"
              value={tab.search.query}
              onChange={(e) => setSearch({ query: e.target.value })}
              onKeyDown={(e) => {
                if (e.key === "Escape") {
                  if (tab.search.query) setSearch({ query: "" });
                  else (e.target as HTMLInputElement).blur();
                  e.stopPropagation();
                }
              }}
            />
            <button className={tab.search.caseSensitive ? "tog tog-on" : "tog"} onClick={() => setSearch({ caseSensitive: !tab.search.caseSensitive })} title="Case sensitive">
              Aa
            </button>
            <button className={tab.search.regex ? "tog tog-on" : "tog"} onClick={() => setSearch({ regex: !tab.search.regex })} title="Regular expression">
              .*
            </button>
          </div>
          <button onClick={() => void createFromYaml()}>+ Create</button>
        </div>
        {view.searchError && <div className="banner banner-error">Search: {view.searchError}</div>}
        {state === "Stale" && <StaleBanner since={st?.staleSince} />}
        {state === "Failed" && view.hasRows && (
          <div className="banner banner-error">
            {st?.error?.message ?? "Failed"} (showing last known data)
            {st?.error?.detail && <pre>{st.error.detail}</pre>}
          </div>
        )}
        <div className="resbody" data-testid="resbody" data-state={state ?? "none"}>
          {body}
        </div>
        {menu && (
          <ContextMenu x={menu.x} y={menu.y} onClose={closeMenu} testId="column-menu">
            <div className="menu-head">Columns</div>
            {ordered.map((c) => (
              <MenuCheck
                key={c.col.name}
                label={c.col.wide ? `${c.col.name} (wide)` : c.col.name}
                checked={c.col.name === "Name" || !layout?.hidden.includes(c.col.name)}
                disabled={c.col.name === "Name"}
                onChange={(v) => toggleColumn(c.col.name, v)}
              />
            ))}
            <MenuSep />
            <MenuItem
              disabled={effSort.default}
              testId="default-sort"
              onClick={() => {
                updateTab(tab.id, { sort: { column: "", desc: false } });
                closeMenu();
              }}
            >
              Default sort (newest first)
            </MenuItem>
            <MenuItem
              testId="reset-columns"
              onClick={() => {
                resetColumns();
                closeMenu();
              }}
            >
              Reset columns
            </MenuItem>
          </ContextMenu>
        )}
        {rowMenu && (
          <ContextMenu x={rowMenu.x} y={rowMenu.y} onClose={closeRowMenu} testId="row-menu">
            <div className="menu-head mono">{rowMenu.row.ref.name}</div>
            <MenuItem
              testId="row-logs"
              onClick={() => {
                openRowLogs(rowMenu.row);
                closeRowMenu();
              }}
            >
              Logs<span className="menu-key">l</span>
            </MenuItem>
            <MenuItem
              onClick={() => {
                openDetail(rowMenu.row.ref, rowMenu.row);
                closeRowMenu();
              }}
            >
              Details<span className="menu-key">Enter</span>
            </MenuItem>
          </ContextMenu>
        )}
      </div>
      {tab.detail && (
        <>
          <Splitter onDrag={(dx) => setState((s) => ({ detailWidth: Math.max(360, Math.min(1400, (document.querySelector(".resview")?.clientWidth ?? 1800) - 320, s.detailWidth - dx)) }))} />
          <div className="detail" style={{ width: detailWidth }}>
            <DetailPanel key={JSON.stringify(tab.detail.ref)} tab={tab} target={tab.detail} onClose={() => updateTab(tab.id, { detail: null, detailBack: [] })} />
          </div>
        </>
      )}
    </div>
  );
}

export function Splitter({ onDrag, vertical }: { onDrag: (d: number) => void; vertical?: boolean }) {
  return (
    <div
      className={vertical ? "splitter-h" : "splitter-v"}
      onMouseDown={(e) => {
        e.preventDefault();
        let last = vertical ? e.clientY : e.clientX;
        const move = (ev: MouseEvent) => {
          const cur = vertical ? ev.clientY : ev.clientX;
          onDrag(cur - last);
          last = cur;
        };
        const up = () => {
          window.removeEventListener("mousemove", move);
          window.removeEventListener("mouseup", up);
        };
        window.addEventListener("mousemove", move);
        window.addEventListener("mouseup", up);
      }}
    />
  );
}
