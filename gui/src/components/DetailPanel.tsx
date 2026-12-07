import { useEffect, useMemo, useState } from "react";
import { parse as parseYaml, parseDocument } from "yaml";
import * as P from "../api/protocol";
import type { ApplyResult, Detail, DetailEvent, Error as CoreError, ObjectRef } from "../api/types";
import {
  applyWithProtected,
  cordonNode,
  deleteObject,
  drainNode,
  evictPod,
  openLogs,
  openShell,
  portsFromYaml,
  restartObject,
  scaleObject,
  startPortForward,
} from "../lib/actions";
import { gvrKey, refKey } from "../lib/format";
import { canRestart, canScale, isNode, isPod, isService, isWorkload } from "../lib/kinds";
import { client, errText } from "../lib/rpc";
import { toast, updateTab, useStore, type DetailTarget, type Tab } from "../lib/store";
import { CellView } from "./Cells";
import { DiffEditor, YamlEditor } from "./Editor";
import { Overview } from "./Sections";
import { seqGate } from "../lib/seq";

type Mode = "view" | "edit" | "conflict";
type Pane = "overview" | "yaml";

// The pane picked last, used for the next detail that has an overview.
let preferredPane: Pane = "overview";

function setResourceVersion(yaml: string, rv: string): string {
  const doc = parseDocument(yaml);
  doc.setIn(["metadata", "resourceVersion"], rv);
  return doc.toString();
}

function readRV(yaml: string): string {
  try {
    const o = parseYaml(yaml) as { metadata?: { resourceVersion?: string } };
    return o?.metadata?.resourceVersion ?? "";
  } catch {
    return "";
  }
}

// KnownFields shows what a detail knows before the full object arrives: the name and namespace,
// and the cells of the table row it was opened from.
function KnownFields({ target, open }: { target: DetailTarget; open: (ref: ObjectRef) => void }) {
  const { ref, row, columns } = target;
  const cells = (columns ?? []).map((c, i) => ({ c, cell: row?.cells[i] })).filter((x) => x.cell && x.c.name !== "Name" && x.c.name !== "Namespace");
  return (
    <div className="overview" data-testid="detail-placeholder">
      <div className="ov-section">
        <div className="ov-fields">
          <div className="ov-field" data-field="Name">
            <span className="ov-k">Name</span>
            <span className="ov-v mono">{ref.name}</span>
          </div>
          {ref.namespace && (
            <div className="ov-field" data-field="Namespace">
              <span className="ov-k">Namespace</span>
              <span className="ov-v mono">{ref.namespace}</span>
            </div>
          )}
          {cells.map(({ c, cell }) => (
            <div key={c.name} className="ov-field" data-field={c.name}>
              <span className="ov-k">{c.name}</span>
              <span className="ov-v">
                <CellView cell={cell!} onLink={open} />
              </span>
            </div>
          ))}
        </div>
        <div className="ov-note muted">Loading {ref.name}…</div>
      </div>
    </div>
  );
}

export function DetailPanel({ tab, target, onClose }: { tab: Tab; target: DetailTarget; onClose: () => void }) {
  const ref = target.ref;
  const kindName = useStore((s) => s.resources[ref.context]?.list?.find((k) => gvrKey(k.gvr) === gvrKey(ref.gvr))?.kind);
  const conn = useStore((s) => s.conn);
  const gen = useStore((s) => s.gen);
  const [detail, setDetail] = useState<Detail | null>(null);
  const [err, setErr] = useState<CoreError | null>(null);
  const [mode, setMode] = useState<Mode>("view");
  const [draft, setDraft] = useState("");
  const [current, setCurrent] = useState("");
  const [saveErr, setSaveErr] = useState<CoreError | null>(null);
  const [busy, setBusy] = useState(false);
  const [container, setContainer] = useState("");
  const [pane, setPaneState] = useState<Pane>(preferredPane);
  const setPane = (p: Pane) => {
    preferredPane = p;
    setPaneState(p);
  };
  // openRelated opens an owner or child object, remembering this detail for Back.
  const openRelated = (r: ObjectRef) => updateTab(tab.id, (t) => ({ detail: { ref: r }, detailBack: t.detail ? [...t.detailBack, t.detail] : t.detailBack }));
  const goBack = () => updateTab(tab.id, (t) => ({ detail: t.detailBack[t.detailBack.length - 1] ?? null, detailBack: t.detailBack.slice(0, -1) }));

  const key = refKey(ref);
  useEffect(() => {
    if (conn !== "open") return;
    let id: string | null = null;
    let closed = false;
    const early: DetailEvent[] = [];
    const newer = seqGate();
    const apply = (d: DetailEvent) => {
      if (!newer(d.seq)) return;
      if (d.detail) setDetail(d.detail);
      setErr(d.error ?? null);
    };
    const off = client.on("detail", (ev) => {
      const d = ev.detail!;
      if (id === null) early.push(d);
      else if (d.id === id) apply(d);
    });
    // get covers the first snapshot in case the first detail event arrives before registration.
    client.call<Detail>(P.MGet, { ref }).then(
      (d) => !closed && setDetail((cur) => cur ?? d),
      (e) => !closed && setErr({ kind: e.kind ?? "", message: errText(e), detail: e.detail }),
    );
    client.call<string>(P.MOpenDetail, { ref }).then(
      (v) => {
        if (closed) {
          void client.call(P.MCloseDetail, { id: v }).catch(() => {});
          return;
        }
        id = v;
        for (const d of early) if (d.id === v) apply(d);
      },
      () => {},
    );
    return () => {
      closed = true;
      off();
      if (id) void client.call(P.MCloseDetail, { id }).catch(() => {});
    };
    // ref is captured by key.
  }, [conn, gen, key]);

  const containers = useMemo(() => {
    const c = [...(detail?.containers ?? [])];
    const init = detail?.initContainers ?? [];
    return { c, init };
  }, [detail?.containers, detail?.initContainers]);
  useEffect(() => {
    if (!container && containers.c[0]) setContainer(containers.c[0]);
  }, [containers, container]);

  const parsed = useMemo(() => {
    try {
      return (parseYaml(detail?.yaml ?? "") ?? {}) as { spec?: { replicas?: number; unschedulable?: boolean } };
    } catch {
      return {};
    }
  }, [detail?.yaml]);

  const save = async (manifest: string) => {
    setBusy(true);
    setSaveErr(null);
    try {
      const r = await applyWithProtected((c) => client.call<ApplyResult>(P.MEdit, { ref, manifest, confirm: c }));
      if (!r) return;
      if (r.ok) {
        setMode("view");
        if (r.result) setDetail(r.result);
        toast("info", `Saved ${ref.name}`);
      } else if (r.error?.kind === "Conflict") {
        setCurrent(r.current ?? "");
        setMode("conflict");
      } else setSaveErr(r.error ?? { kind: "", message: "edit failed" });
    } catch (e) {
      setSaveErr({ kind: "", message: errText(e) });
    } finally {
      setBusy(false);
    }
  };

  const pod = isPod(ref.gvr);
  const node = isNode(ref.gvr);
  const overview = !!detail?.overview?.length;
  const showOverview = overview && pane === "overview" && mode === "view" && !!detail;

  return (
    <div className="detail-inner" data-testid="detail">
      <div className="detail-head">
        {tab.detailBack.length > 0 && (
          <button className="btn-back" onClick={goBack} title={`Back to ${tab.detailBack[tab.detailBack.length - 1].ref.name}`} data-testid="detail-back">
            ‹
          </button>
        )}
        <div className="detail-titles">
          <div className="detail-kind">{detail?.kind ?? kindName ?? ref.gvr.resource}</div>
          <div className="detail-name mono">{ref.name}</div>
          <div className="detail-meta">
            <span className="target-context">{ref.context}</span>
            {ref.namespace && <span className="mono">ns {ref.namespace}</span>}
          </div>
        </div>
        <button className="btn-close" onClick={onClose} title="Close (Esc)">
          ×
        </button>
      </div>
      {mode === "view" && (
        <div className="detail-actions">
          <button onClick={() => detail && (setDraft(detail.yaml), setSaveErr(null), setPaneState("yaml"), setMode("edit"))} disabled={!detail || detail.deleted}>
            Edit
          </button>
          {pod && (
            <>
              <select value={container} onChange={(e) => setContainer(e.target.value)} data-testid="container-select">
                {containers.c.map((c) => (
                  <option key={c} value={c}>
                    {c}
                  </option>
                ))}
                {containers.init.map((c) => (
                  <option key={c} value={c}>
                    {c} (init)
                  </option>
                ))}
              </select>
              <button onClick={() => container && openLogs(ref, container)} disabled={!container} data-testid="action-logs">
                Logs
              </button>
              <button onClick={() => container && openShell(ref, container)} disabled={!container} data-testid="action-shell">
                Shell
              </button>
              <button onClick={() => void evictPod(ref)}>Evict</button>
            </>
          )}
          {isWorkload(ref.gvr) && (
            <button onClick={() => openLogs(ref, "")} title="Merged log of every pod" data-testid="action-logs">
              Logs
            </button>
          )}
          {(pod || isService(ref.gvr)) && <button onClick={() => void startPortForward(ref, portsFromYaml(detail?.yaml ?? "", isService(ref.gvr)))}>Port-forward</button>}
          {canScale(ref.gvr) && <button onClick={() => void scaleObject(ref, parsed.spec?.replicas ?? 0)}>Scale</button>}
          {canRestart(ref.gvr) && <button onClick={() => void restartObject(ref)}>Restart</button>}
          {node && (
            <>
              {parsed.spec?.unschedulable ? (
                <button onClick={() => void cordonNode(ref.context, ref.name, false)}>Uncordon</button>
              ) : (
                <button onClick={() => void cordonNode(ref.context, ref.name, true)}>Cordon</button>
              )}
              <button className="btn-danger-outline" onClick={() => void drainNode(ref.context, ref.name)}>
                Drain
              </button>
            </>
          )}
          <span className="spacer" />
          <button className="btn-danger-outline" onClick={() => void deleteObject(ref)} data-testid="action-delete">
            Delete
          </button>
        </div>
      )}
      {detail?.deleted && <div className="banner banner-error">This object was deleted.</div>}
      {err && (
        <div className="banner banner-error">
          {err.message}
          {err.detail && <pre>{err.detail}</pre>}
        </div>
      )}
      {overview && mode === "view" && (
        <div className="detail-panes" role="tablist">
          <button className={`pane-tab ${pane === "overview" ? "pane-on" : ""}`} onClick={() => setPane("overview")} data-testid="pane-overview" role="tab">
            Overview
          </button>
          <button className={`pane-tab ${pane === "yaml" ? "pane-on" : ""}`} onClick={() => setPane("yaml")} data-testid="pane-yaml" role="tab">
            YAML
          </button>
        </div>
      )}
      {mode === "edit" && (
        <div className="detail-actions">
          <span className="edit-label">Editing {ref.name}</span>
          <span className="spacer" />
          <button onClick={() => setMode("view")}>Cancel</button>
          <button className="btn-primary" disabled={busy} onClick={() => void save(draft)} data-testid="edit-save">
            {busy ? "Saving…" : "Save"}
          </button>
        </div>
      )}
      {mode === "conflict" && (
        <div className="detail-actions conflict-bar">
          <span className="edit-label">Conflict: the object changed on the server. Left: server. Right: yours (editable).</span>
          <span className="spacer" />
          <button onClick={() => setMode("view")}>Discard mine, reload</button>
          <button onClick={() => setMode("edit")}>Back to editing</button>
          <button className="btn-primary" disabled={busy} onClick={() => void save(setResourceVersion(draft, readRV(current)))}>
            Re-apply mine on top
          </button>
        </div>
      )}
      {saveErr && (
        <div className="banner banner-error" data-testid="save-error">
          {saveErr.kind ? `${saveErr.kind}: ` : ""}
          {saveErr.message}
          {saveErr.detail && <pre>{saveErr.detail}</pre>}
        </div>
      )}
      <div className={showOverview || (!detail && !err) ? "detail-overview" : "detail-editor"}>
        {!detail && !err ? (
          <KnownFields target={target} open={openRelated} />
        ) : showOverview ? (
          <Overview detail={detail!} open={openRelated} />
        ) : mode === "conflict" ? (
          <DiffEditor original={current} modified={draft} onModifiedChange={setDraft} />
        ) : detail ? (
          <YamlEditor
            value={mode === "edit" ? draft : detail.yaml}
            readOnly={mode !== "edit"}
            onChange={mode === "edit" ? setDraft : undefined}
            schemaFor={mode === "edit" ? { context: ref.context, gvr: ref.gvr } : undefined}
            testId="detail-yaml"
          />
        ) : null}
      </div>
      <div className="detail-foot muted">
        {tab.context === ref.context ? "" : `context ${ref.context} · `}resourceVersion {detail?.resourceVersion ?? "?"}
      </div>
    </div>
  );
}
