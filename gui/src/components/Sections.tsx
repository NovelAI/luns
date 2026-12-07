// The overview: renders the sections core builds for every detail (owners, fields, tables,
// chips, text blocks, live related views, used by, resources and usage, environment, Secret
// data, and actions) generically by section kind.
import { useEffect, useRef, useState, type ReactNode } from "react";
import * as P from "../api/protocol";
import type {
  ActionResult,
  ContainerEnv,
  ContainerUsage,
  Detail,
  EnvSection,
  EnvVar,
  Error as CoreError,
  KeyValue,
  ObjectRef,
  OverviewAction,
  OverviewCell,
  OverviewField,
  OverviewSection,
  OverviewTable,
  OwnerRef,
  OwnersSection,
  PodMetrics,
  RelatedView,
  Row,
  SecretData,
  SecretSection,
  TextBlock,
  Usage,
  UsageSection,
  UsedByResult,
  ViewSpec,
} from "../api/types";
import { runOverviewAction } from "../lib/actions";
import { colorFor, envCategory } from "../lib/color";
import { humanDuration, num, refKey, useNow } from "../lib/format";
import { client, errText, RpcError } from "../lib/rpc";
import { bridge } from "../lib/session";
import { toast } from "../lib/store";
import { useRows } from "../lib/useRows";
import { CellView } from "./Cells";

export function errorOf(e: unknown): CoreError {
  return e instanceof RpcError ? { kind: e.kind, message: e.message, detail: e.detail } : { kind: "", message: errText(e) };
}

export function ErrorText({ e }: { e: CoreError }) {
  return <span className="st-error">{e.kind === "Forbidden" ? "forbidden" : e.message}</span>;
}

// Expanded state of collapsible sections, by title, for the rest of the session.
const expanded = new Map<string, boolean>();

export function Section({
  title,
  children,
  right,
  testId,
  collapsible,
  count,
}: {
  title: string;
  children: ReactNode;
  right?: ReactNode;
  testId?: string;
  collapsible?: boolean;
  count?: number;
}) {
  const [open, setOpen] = useState(() => !collapsible || (expanded.get(title) ?? false));
  const toggle = () => {
    expanded.set(title, !open);
    setOpen(!open);
  };
  return (
    <section className="ov-section" data-testid={testId} data-section={title} data-open={open ? "true" : "false"}>
      <div className={`ov-title ${collapsible ? "ov-toggle" : ""}`} onClick={collapsible ? toggle : undefined} data-testid={collapsible ? "section-toggle" : undefined}>
        {collapsible && <span className="ov-caret">{open ? "▾" : "▸"}</span>}
        <span>{title}</span>
        {count !== undefined && <span className="ov-title-count">{count}</span>}
        <span className="spacer" />
        {right}
      </div>
      {open && children}
    </section>
  );
}

// absTime formats a timestamp in local time, shorter the closer it is to now:
// a time of day today, month and day this year, the full date otherwise.
export function absTime(ts: string, now: number): string {
  const d = new Date(ts);
  if (isNaN(d.getTime())) return ts;
  const n = new Date(now);
  const p = (x: number) => String(x).padStart(2, "0");
  const time = `${p(d.getHours())}:${p(d.getMinutes())}`;
  if (d.toDateString() === n.toDateString()) return `${time}:${p(d.getSeconds())}`;
  if (d.getFullYear() === n.getFullYear()) return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${time}`;
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`;
}

// TimeText shows a timestamp as an age, as tables do, followed by the local time.
// The full timestamp is the title.
export function TimeText({ ts }: { ts: string }) {
  const now = useNow();
  const t = Date.parse(ts);
  if (isNaN(t)) return <span>{ts}</span>;
  const age = t > now ? `in ${humanDuration(t - now)}` : `${humanDuration(now - t)} ago`;
  return (
    <span className="ov-time" title={new Date(t).toString()} data-time={ts}>
      {age} <span className="ov-abs">{absTime(ts, now)}</span>
    </span>
  );
}

// Value renders a field value or table cell: a link, a time, or text with its status class.
function Value({ v, open }: { v: OverviewField | OverviewCell; open: (ref: ObjectRef) => void }) {
  const text = "value" in v ? v.value : v.text;
  if (v.time) return <TimeText ts={v.time} />;
  if (v.link)
    return (
      <a
        className="link mono"
        onClick={(e) => {
          e.stopPropagation();
          open(v.link!);
        }}
        data-testid="ov-link"
      >
        {text}
      </a>
    );
  if (v.class) return <span className={`st-${v.class}`}>{text}</span>;
  return <>{text}</>;
}

function FieldsView({ fields, open }: { fields: OverviewField[]; open: (ref: ObjectRef) => void }) {
  return (
    <div className="ov-fields">
      {fields.map((f, i) => (
        <div key={i} className="ov-field" data-field={f.label}>
          <span className="ov-k">{f.label}</span>
          <span className="ov-v">
            <Value v={f} open={open} />
          </span>
        </div>
      ))}
    </div>
  );
}

function TableView({ table, open }: { table: OverviewTable; open: (ref: ObjectRef) => void }) {
  const numeric = table.columns.map((_, c) => table.rows.some((r) => !!r[c]?.text) && table.rows.every((r) => !r[c]?.text || /^-?\d[\d,]*(\.\d+)?[a-zA-Z%]*$/.test(r[c].text)));
  return (
    <table className="ov-table ov-rows ov-gtable">
      <thead>
        <tr>
          {table.columns.map((c, i) => (
            <th key={i} className={numeric[i] ? "num" : undefined}>
              {c}
            </th>
          ))}
        </tr>
      </thead>
      <tbody>
        {table.rows.map((r, i) => (
          <tr key={i} data-row={r[0]?.text}>
            {table.columns.map((_, j) => (
              <td key={j} className={numeric[j] ? "num" : undefined}>
                {r[j] ? <Value v={r[j]} open={open} /> : null}
              </td>
            ))}
          </tr>
        ))}
      </tbody>
    </table>
  );
}

// A chip value longer than this shows its start until clicked.
const CHIP_MAX = 96;

function Chip({ kv }: { kv: KeyValue }) {
  const [full, setFull] = useState(false);
  const v = kv.value ?? "";
  const long = v.length > CHIP_MAX;
  return (
    <span className={`kv-chip ${long ? "kv-long" : ""}`} data-key={kv.key} onClick={long ? () => setFull(!full) : undefined}>
      <span className="kv-k">{kv.key}</span>
      {v !== "" && (
        <>
          <span className="kv-eq">=</span>
          <span className="kv-v">{long && !full ? v.slice(0, CHIP_MAX) : v}</span>
          {long && <span className="kv-more">{full ? " less" : ` … +${num(v.length - CHIP_MAX)} chars`}</span>}
        </>
      )}
    </span>
  );
}

function LabelsView({ labels }: { labels: KeyValue[] }) {
  return (
    <div className="kv-chips">
      {labels.map((kv) => (
        <Chip key={kv.key} kv={kv} />
      ))}
    </div>
  );
}

// A text block longer than this many lines starts folded.
const TEXT_LINES = 6;
// A one-line value up to this length shows as a key and value row, as env variables do.
const TEXT_INLINE = 120;

function isInline(b: TextBlock): boolean {
  if (b.binary) return true;
  const t = b.text.endsWith("\n") ? b.text.slice(0, -1) : b.text;
  return !t.includes("\n") && t.length <= TEXT_INLINE;
}

function copyText(name: string, text: string) {
  bridge.copyText(text);
  toast("info", `Copied ${name}`);
}

// TextsView shows short values as dense key and value rows and longer ones as blocks.
function TextsView({ texts }: { texts: TextBlock[] }) {
  const inline = texts.filter(isInline);
  return (
    <>
      {inline.length > 0 && (
        <table className="ov-table ov-envtable ov-texts">
          <tbody>
            {inline.map((b) => (
              <tr key={b.name} data-text={b.name}>
                <td className="mono ov-envname">{b.name}</td>
                <td className="mono ov-envval">
                  {b.binary ? (
                    <span className="muted">binary, {num(b.size)} bytes</span>
                  ) : (
                    <span data-testid="text-value">{b.text === "" ? <span className="muted">(empty)</span> : b.text.replace(/\n$/, "")}</span>
                  )}
                </td>
                <td className="ov-envact">
                  {!b.binary && (
                    <button className="btn-small" onClick={() => copyText(b.name, b.text)} data-testid="text-copy">
                      copy
                    </button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {texts
        .filter((b) => !isInline(b))
        .map((b) => (
          <TextBlockView key={b.name} b={b} />
        ))}
    </>
  );
}

function TextBlockView({ b }: { b: TextBlock }) {
  const [full, setFull] = useState(false);
  const all = b.text.split("\n");
  if (b.text.endsWith("\n")) all.pop();
  const lines = all.length;
  const long = lines > TEXT_LINES;
  const shown = long && !full ? all.slice(0, TEXT_LINES).join("\n") : all.join("\n");
  return (
    <div className="ov-textblock" data-text={b.name}>
      <div className="ov-texthead">
        <span className="mono ov-textname">{b.name}</span>
        <span className="muted">
          {num(b.size)} bytes, {num(lines)} {lines === 1 ? "line" : "lines"}
        </span>
        <span className="spacer" />
        {long && (
          <button className="btn-small" onClick={() => setFull(!full)} data-testid="text-expand">
            {full ? "fold" : `show all ${num(lines)} lines`}
          </button>
        )}
        <button className="btn-small" onClick={() => copyText(b.name, b.text)} data-testid="text-copy">
          copy
        </button>
      </div>
      <pre className="ov-pre" data-testid="text-value">
        {shown}
      </pre>
      {long && !full && <div className="ov-more muted">{num(lines - TEXT_LINES)} more lines</div>}
    </div>
  );
}

// ChildTable lists a view's rows with a chosen set of columns, or every column when none
// are given; columns the view lacks are skipped. Clicking a row opens its detail.
export function ChildTable({
  spec,
  columns,
  open,
  testId,
  mark,
  empty,
}: {
  spec: ViewSpec;
  columns?: string[];
  open?: (ref: ObjectRef) => void;
  testId: string;
  mark?: string;
  empty?: string;
}) {
  const h = useRows(spec, 100);
  const names = columns?.length ? columns : h.columns.map((c) => c.name);
  const cols = names.map((n) => ({ n, i: h.columns.findIndex((c) => c.name === n) })).filter((c) => c.i >= 0);
  if (h.error && !h.rows.length)
    return (
      <div className="ov-note" data-testid={testId}>
        <ErrorText e={h.error} />
      </div>
    );
  if (h.state !== "Synced" && h.state !== "Stale" && !h.rows.length) return <div className="ov-note muted">Loading…</div>;
  if (!h.rows.length)
    return (
      <div className="ov-note muted" data-testid={testId}>
        {empty ?? "None."}
      </div>
    );
  return (
    <div className="ov-hscroll">
      <table className="ov-table ov-rows" data-testid={testId}>
        <thead>
          <tr>
            {cols.map((c) => (
              <th key={c.n} className={h.columns[c.i].kind === "Number" ? "num" : undefined}>
                {c.n}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {h.rows.map((r: Row) => (
            <tr key={r.key} className={`${open ? "ov-click" : ""} ${mark === r.ref.name ? "ov-mark" : ""}`} data-name={r.ref.name} onClick={() => open?.(r.ref)}>
              {cols.map((c) => (
                <td key={c.n} className={h.columns[c.i].kind === "Number" ? "num" : c.n === "Message" ? "ov-wrap" : undefined}>
                  <CellView cell={r.cells[c.i] ?? { k: "Text" }} name={c.i === 0} onLink={(ref) => open?.(ref)} />
                </td>
              ))}
            </tr>
          ))}
        </tbody>
        {h.total > h.rows.length && (
          <tfoot>
            <tr>
              <td colSpan={cols.length} className="muted">
                {h.total - h.rows.length} more not shown
              </td>
            </tr>
          </tfoot>
        )}
      </table>
    </div>
  );
}

function RelatedSection({ related, open, created }: { related: RelatedView; open: (ref: ObjectRef) => void; created?: ObjectRef }) {
  const g = related.spec.gvr;
  const mark = created && created.gvr.group === g.group && created.gvr.resource === g.resource ? created.name : undefined;
  return <ChildTable spec={related.spec} columns={related.columns} open={open} testId="related" mark={mark} />;
}

// usageText describes one reference in words, for example "env DB_URL from key url in container app".
export function usageText(u: Usage): string {
  const parts: string[] = [];
  switch (u.kind) {
    case "env":
      parts.push(`env ${u.name ?? ""}`);
      if (u.key) parts.push(`from key ${u.key}`);
      break;
    case "envFrom":
      parts.push("envFrom");
      break;
    case "volume":
      parts.push(`volume ${u.name ?? ""}`);
      if (u.key) parts.push(`key ${u.key}`);
      break;
    case "projectedVolume":
      parts.push(`projected volume ${u.name ?? ""}`);
      if (u.key) parts.push(`key ${u.key}`);
      break;
    case "imagePullSecret":
      parts.push("image pull secret");
      break;
    case "serviceAccountName":
      parts.push("service account");
      break;
    case "volumeClaimTemplate":
      parts.push(`volume claim template ${u.name ?? ""}`);
      break;
    default:
      parts.push(`${u.kind} ${u.name ?? ""}`);
  }
  if (u.container) parts.push(`in container ${u.container}`);
  return parts.map((p) => p.trim()).join(" ");
}

// UsedBySection asks core for the pods and workloads that reference the object once the
// section scrolls into view, and again on refresh.
function UsedBySection({ target, open }: { target: ObjectRef; open: (ref: ObjectRef) => void }) {
  const el = useRef<HTMLDivElement>(null);
  const [visible, setVisible] = useState(false);
  const [n, setN] = useState(0);
  const [res, setRes] = useState<UsedByResult | null>(null);
  const [err, setErr] = useState<CoreError | null>(null);
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    if (visible || !el.current) return;
    const io = new IntersectionObserver((es) => es.some((e) => e.isIntersecting) && setVisible(true));
    io.observe(el.current);
    return () => io.disconnect();
  }, [visible]);
  const key = refKey(target);
  useEffect(() => {
    if (!visible) return;
    let live = true;
    setBusy(true);
    client.call<UsedByResult>(P.MUsedBy, { ref: target }).then(
      (r) => live && (setRes({ ...r, entries: r.entries ?? [] }), setErr(null), setBusy(false)),
      (e) => live && (setErr(errorOf(e)), setBusy(false)),
    );
    return () => {
      live = false;
    };
    // target is captured by key.
  }, [visible, key, n]);
  return (
    <div ref={el} data-testid="used-by" data-state={busy ? "loading" : res ? "loaded" : err ? "failed" : "idle"}>
      <div className="ov-usedby-bar">
        <span className="muted">{busy ? "Scanning pods and workloads…" : res?.entries.length ? `${res.entries.length} ${res.entries.length === 1 ? "reference" : "references"} in namespace ${target.namespace ?? ""}` : ""}</span>
        <span className="spacer" />
        <button className="btn-small" disabled={busy} onClick={() => setN(n + 1)} data-testid="used-by-refresh">
          refresh
        </button>
      </div>
      {err && (
        <div className="ov-note">
          <ErrorText e={err} />
        </div>
      )}
      {res && res.entries.length === 0 && <div className="ov-note muted">No pod or workload in namespace {target.namespace} references it.</div>}
      {res && res.entries.length > 0 && (
        <table className="ov-table ov-usedby">
          <tbody>
            {res.entries.map((e) => (
              <tr key={`${e.kind}/${e.ref.name}`} data-kind={e.kind} data-name={e.ref.name}>
                <td className="ov-usedby-kind muted">{e.kind}</td>
                <td>
                  <div className="ov-usedby-head">
                    <a className="link mono" onClick={() => open(e.ref)} data-testid="used-by-link">
                      {e.ref.name}
                    </a>
                    {e.owner && (
                      <span className="ov-usedby-owner">
                        <span className="muted">controlled by {e.owner.kind} </span>
                        {e.owner.resolved ? (
                          <a className="link mono" onClick={() => open(e.owner!.ref)}>
                            {e.owner.ref.name}
                          </a>
                        ) : (
                          <span className="mono">{e.owner.ref.name}</span>
                        )}
                      </span>
                    )}
                  </div>
                  {e.usages.map((u, i) => (
                    <div key={i} className="ov-usage-line" data-usage={u.kind}>
                      {usageText(u)}
                    </div>
                  ))}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {(res?.errors ?? []).map((x) => (
        <div key={x.kind} className="ov-note" data-testid="used-by-error">
          <span className="muted">{x.kind}: </span>
          {x.error.kind === "Forbidden" ? <span className="muted">forbidden, not scanned</span> : <span className="st-error">{x.error.message}</span>}
        </div>
      ))}
    </div>
  );
}

// ---- owners ----

// OwnersView lists the owner references at once and continues the controlling owner with its
// own owners up to the top once core has followed the chain.
function OwnersView({ s, open }: { s: OwnersSection; open: (ref: ObjectRef) => void }) {
  const [chain, setChain] = useState<OwnerRef[] | null>(null);
  const [err, setErr] = useState<CoreError | null>(null);
  const key = `${refKey(s.ref)}|${s.owners.map((o) => o.uid).join(",")}`;
  useEffect(() => {
    let live = true;
    setErr(null);
    client.call<OwnerRef[]>(P.MOwnerChain, { ref: s.ref }).then(
      (c) => live && setChain(c ?? []),
      (e) => live && setErr(errorOf(e)),
    );
    return () => {
      live = false;
    };
    // s.ref is captured by key.
  }, [key]);
  return (
    <div className="ov-fields" data-testid="owners">
      {s.owners.flatMap((o) => [
        <OwnerLine key={o.uid} o={o} label={o.controller ? "Controlled by" : "Owner"} depth={0} testId="owner-link" open={open} />,
        ...(o.controller && chain?.[0]?.uid === o.uid
          ? chain.slice(1).map((u, i) => <OwnerLine key={u.uid} o={u} label="" depth={i + 1} testId="owner-chain-link" open={open} />)
          : []),
      ])}
      {err && (
        <div className="ov-field">
          <span className="ov-k">Owner chain</span>
          <span className="ov-v">
            <ErrorText e={err} />
          </span>
        </div>
      )}
    </div>
  );
}

function OwnerLine({ o, label, depth, testId, open }: { o: OwnerRef; label: string; depth: number; testId: string; open: (ref: ObjectRef) => void }) {
  return (
    <div className="ov-field" data-owner={o.kind}>
      <span className="ov-k">{label}</span>
      <span className="ov-v" style={depth ? { paddingLeft: (depth - 1) * 14 } : undefined}>
        {depth > 0 && <span className="muted">↳ </span>}
        <span className="muted">{o.kind} </span>
        {o.resolved ? (
          <a className="link mono" onClick={() => open(o.ref)} data-testid={testId}>
            {o.ref.name}
          </a>
        ) : (
          <span className="mono" title="This kind is not served by the cluster">
            {o.ref.name}
          </span>
        )}
      </span>
    </div>
  );
}

// ---- usage ----

export function cpuText(milli: number): string {
  if (milli < 1000) return `${milli}m`;
  return `${Number((milli / 1000).toFixed(2))}`;
}

export function memText(bytes: number): string {
  const mi = bytes / 1024 / 1024;
  if (mi < 1) return `${Math.round(bytes / 1024)}Ki`;
  if (mi < 1024) return `${Number(mi.toFixed(1))}Mi`;
  return `${Number((mi / 1024).toFixed(2))}Gi`;
}

// UsageView shows requests and limits per container and reads current usage from
// metrics.k8s.io when it appears, and again on refresh.
function UsageView({ s }: { s: UsageSection }) {
  const [m, setM] = useState<PodMetrics | null>(null);
  const [err, setErr] = useState<CoreError | null>(null);
  const [n, setN] = useState(0);
  const key = refKey(s.ref);
  useEffect(() => {
    let live = true;
    setErr(null);
    client.call<PodMetrics>(P.MPodMetrics, { ref: s.ref }).then(
      (r) => live && setM(r),
      (e) => live && setErr(errorOf(e)),
    );
    return () => {
      live = false;
    };
    // s.ref is captured by key.
  }, [key, n]);
  const usageCell = (name: string, f: (u: ContainerUsage) => string) => {
    if (err) return <ErrorText e={err} />;
    if (!m) return <span className="muted">…</span>;
    if (!m.available) return <span className="muted">unavailable</span>;
    const u = m.containers?.find((c) => c.name === name);
    return u ? <span className="ov-usage">{f(u)}</span> : <span className="muted">-</span>;
  };
  const q = (v?: string) => v ?? <span className="muted">-</span>;
  const dash = <span className="muted">-</span>;
  const others = s.containers.flatMap((r) =>
    [...new Set([...Object.keys(r.requests ?? {}), ...Object.keys(r.limits ?? {})])]
      .filter((k) => k !== "cpu" && k !== "memory")
      .map((k) => `${r.name}: ${k} ${r.requests?.[k] ?? "-"} / ${r.limits?.[k] ?? "-"}`),
  );
  return (
    <>
      <table className="ov-table" data-testid="usage">
        <thead>
          <tr>
            <th>Container</th>
            <th className="num">CPU request</th>
            <th className="num">CPU limit</th>
            <th className="num">CPU used</th>
            <th className="num">Memory request</th>
            <th className="num">Memory limit</th>
            <th className="num">Memory used</th>
          </tr>
        </thead>
        <tbody>
          {s.containers.map((r) => (
            <tr key={(r.init ? "i:" : "") + r.name} data-container={r.name}>
              <td className="mono">
                {r.name}
                {r.init && <span className="muted"> init</span>}
              </td>
              <td className="num">{q(r.requests?.cpu)}</td>
              <td className="num">{q(r.limits?.cpu)}</td>
              <td className="num">{r.init ? dash : usageCell(r.name, (u) => cpuText(u.cpuMilli))}</td>
              <td className="num">{q(r.requests?.memory)}</td>
              <td className="num">{q(r.limits?.memory)}</td>
              <td className="num">{r.init ? dash : usageCell(r.name, (u) => memText(u.memoryBytes))}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {others.length > 0 && <div className="ov-note muted">Other resources (request / limit): {others.join(", ")}</div>}
      <div className="ov-usedby-bar">
        <span className="muted" data-testid="metrics-note">
          {err ? (
            <>
              Usage: <ErrorText e={err} />
            </>
          ) : !m ? (
            "Reading usage from metrics.k8s.io…"
          ) : m.available ? (
            `Usage sampled ${m.timestamp ? new Date(m.timestamp).toLocaleTimeString() : ""}${m.window ? ` over ${m.window}` : ""} by metrics-server.`
          ) : (
            `Usage unavailable: ${m.reason ?? "no metrics"}`
          )}
        </span>
        <span className="spacer" />
        <button className="btn-small" onClick={() => setN(n + 1)} title="Read current usage again">
          refresh usage
        </button>
      </div>
    </>
  );
}

// ---- env ----

type Reveal = { value?: string; error?: CoreError; busy?: boolean };

function EnvView({ s, open }: { s: EnvSection; open: (ref: ObjectRef) => void }) {
  return (
    <>
      {s.containers.map((c) => (
        <ContainerEnvView key={c.container} target={s.ref} initial={c} open={open} />
      ))}
    </>
  );
}

// ContainerEnvView lists one container's variables as dense key and value rows. It shows the
// environment from the pod spec until core has resolved ConfigMap values and expanded the
// envFrom sources. Each envFrom source links to its ConfigMap or Secret; a variable's source
// description is its name's title. Names are coloured by their prefix before the first "_".
function ContainerEnvView({ target, initial, open }: { target: ObjectRef; initial: ContainerEnv; open: (ref: ObjectRef) => void }) {
  const [env, setEnv] = useState<ContainerEnv | null>(null);
  const [err, setErr] = useState<CoreError | null>(null);
  const [revealed, setRevealed] = useState<Record<string, Reveal>>({});
  const container = initial.container;
  // The env is read once per container; a changed spec needs a new pod anyway.
  const key = `${refKey(target)}|${container}`;
  useEffect(() => {
    let live = true;
    client.call<ContainerEnv>(P.MPodEnv, { ref: target, container }).then(
      (e) => live && setEnv({ ...e, vars: e.vars ?? [], envFrom: e.envFrom ?? [] }),
      (e) => live && setErr(errorOf(e)),
    );
    return () => {
      live = false;
    };
    // target is captured by key.
  }, [key]);
  const shown = env ?? { ...initial, vars: initial.vars ?? [], envFrom: initial.envFrom ?? [] };
  const reveal = (v: EnvVar, id: string) => {
    if (revealed[id]?.value !== undefined) {
      setRevealed((r) => ({ ...r, [id]: {} }));
      return;
    }
    setRevealed((r) => ({ ...r, [id]: { busy: true } }));
    const secret: ObjectRef = v.link ?? { context: target.context, gvr: { group: "", version: "v1", resource: "secrets" }, namespace: target.namespace, name: v.refName ?? "" };
    client.call<string>(P.MSecretValue, { ref: secret, key: v.refKey ?? "" }).then(
      (value) => setRevealed((r) => ({ ...r, [id]: { value } })),
      (e) => setRevealed((r) => ({ ...r, [id]: { error: errorOf(e) } })),
    );
  };
  return (
    <div className="ov-env" data-testid={`env-${container}`} data-resolved={shown.resolved ? "true" : "false"}>
      <div className="ov-sub mono">
        {container}
        {shown.init && <span className="muted"> (init container)</span>}
      </div>
      {err && (
        <div className="ov-note">
          <ErrorText e={err} />
        </div>
      )}
      {shown.vars.length === 0 && shown.envFrom.length === 0 && <div className="ov-note muted">No environment variables.</div>}
      {shown.envFrom.length > 0 && (
        <div className="ov-note">
          {shown.envFrom.map((f, i) => (
            <div key={i} className="ov-envfrom">
              <span className="muted">envFrom</span> {f.source}{" "}
              {f.link ? (
                <a className="link mono" onClick={() => open(f.link!)} data-testid="envfrom-link">
                  {f.name}
                </a>
              ) : (
                <span className="mono">{f.name}</span>
              )}
              {f.prefix && <span className="muted"> prefix {f.prefix}</span>}
              <span className="muted">
                {shown.resolved ? ` · ${f.keys} ${f.keys === 1 ? "key" : "keys"}` : " · …"}
                {f.optional ? " · optional" : ""}
              </span>
              {f.error && (
                <>
                  {" "}
                  <ErrorText e={f.error} />
                </>
              )}
            </div>
          ))}
        </div>
      )}
      {shown.vars.length > 0 && (
        <table className="ov-table ov-envtable">
          <tbody>
            {shown.vars.map((v, i) => {
              const id = `${i}`;
              const r = revealed[id];
              const secret = v.source === "Secret";
              const cat = envCategory(v.name);
              return (
                <tr key={id} className={v.overridden ? "ov-overridden" : undefined} data-env={v.name}>
                  <td
                    className="mono ov-envname"
                    style={cat && !v.overridden ? { color: colorFor(cat) } : undefined}
                    title={`${v.description ?? v.source}${v.overridden ? " (overridden)" : ""}`}
                  >
                    {v.name}
                  </td>
                  <td className="mono ov-envval">
                    {v.error ? (
                      <ErrorText e={v.error} />
                    ) : secret ? (
                      r?.error ? (
                        <ErrorText e={r.error} />
                      ) : r?.value !== undefined ? (
                        <span className="ov-secret-shown">{r.value}</span>
                      ) : (
                        <span className="ov-mask">••••••••</span>
                      )
                    ) : v.source === "ConfigMap" && !shown.resolved ? (
                      <span className="muted">…</span>
                    ) : (
                      (v.value ?? <span className="muted">-</span>)
                    )}
                  </td>
                  <td className="ov-envact">
                    {secret && !v.error && (
                      <button className="btn-small" disabled={r?.busy} onClick={() => reveal(v, id)} data-testid="env-reveal">
                        {r?.value !== undefined ? "hide" : "reveal"}
                      </button>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </div>
  );
}

// ---- secret ----

// SecretView lists a Secret's keys with their sizes, masked. The values are read from core on
// the first reveal or copy, and read again after the keys or sizes change.
function SecretView({ s }: { s: SecretSection }) {
  const [data, setData] = useState<SecretData | null>(null);
  const [err, setErr] = useState<CoreError | null>(null);
  const [busy, setBusy] = useState(false);
  const [all, setAll] = useState(false);
  const [shown, setShown] = useState<Record<string, boolean>>({});
  const keys = s.keys ?? [];
  const key = `${refKey(s.ref)}|${keys.map((k) => `${k.key}:${k.size}`).join(",")}`;
  useEffect(() => setData(null), [key]);
  const load = async (): Promise<SecretData | null> => {
    if (data) return data;
    setBusy(true);
    try {
      const d = await client.call<SecretData>(P.MSecretData, { ref: s.ref });
      const full = { ...d, entries: d.entries ?? [] };
      setData(full);
      setErr(null);
      return full;
    } catch (e) {
      setErr(errorOf(e));
      return null;
    } finally {
      setBusy(false);
    }
  };
  const value = (k: string) => data?.entries.find((e) => e.key === k)?.value;
  const toggle = async (k: string, vis: boolean) => {
    if (!vis && !(await load())) return;
    setShown((x) => ({ ...x, [k]: !vis }));
  };
  const toggleAll = async () => {
    if (!all && !(await load())) return;
    setAll(!all);
    setShown({});
  };
  const copy = async (k: string) => {
    const d = await load();
    const v = d?.entries.find((e) => e.key === k)?.value;
    if (v === undefined) return;
    bridge.copyText(v);
    toast("info", `Copied ${k}`);
  };
  return (
    <div data-testid="secret-data">
      <div className="ov-usedby-bar">
        <span className="muted">
          Type {s.type || "Opaque"} · {keys.length} {keys.length === 1 ? "key" : "keys"}
        </span>
        <span className="spacer" />
        {keys.length > 0 && (
          <button className={`btn-small ${all ? "btn-on" : ""}`} disabled={busy} onClick={() => void toggleAll()} data-testid="secret-reveal-all">
            {all ? "hide all" : "reveal all"}
          </button>
        )}
      </div>
      {err && (
        <div className="ov-note">
          <ErrorText e={err} />
        </div>
      )}
      {keys.length === 0 && <div className="ov-note muted">No data.</div>}
      {keys.length > 0 && (
        <table className="ov-table ov-envtable ov-secret">
          <tbody>
            {keys.map((k) => {
              const vis = (shown[k.key] ?? all) && value(k.key) !== undefined;
              return (
                <tr key={k.key} data-key={k.key}>
                  <td className="mono ov-envname">{k.key}</td>
                  <td className="mono ov-envval">
                    {k.binary && <span className="muted">binary, {num(k.size)} bytes{vis ? ", base64: " : ""}</span>}
                    {vis ? (
                      <span className="ov-secret-shown">{value(k.key)}</span>
                    ) : (
                      <>
                        <span className="ov-mask">••••••••</span>
                        {!k.binary && <span className="muted"> {num(k.size)} bytes</span>}
                      </>
                    )}
                  </td>
                  <td className="ov-envact">
                    <button className="btn-small" disabled={busy} onClick={() => void toggle(k.key, vis)} data-testid="secret-reveal">
                      {vis ? "hide" : "reveal"}
                    </button>{" "}
                    <button className="btn-small" disabled={busy} onClick={() => void copy(k.key)} data-testid="secret-copy">
                      copy
                    </button>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </div>
  );
}

// ---- actions ----

function ActionsView({ actions, target, onResult }: { actions: OverviewAction[]; target: ObjectRef; onResult: (r: ActionResult) => void }) {
  const [busy, setBusy] = useState("");
  const run = async (a: OverviewAction) => {
    setBusy(a.id);
    try {
      const r = await runOverviewAction(target, a);
      if (r) onResult(r);
    } finally {
      setBusy("");
    }
  };
  return (
    <div className="ov-buttons">
      {actions.map((a) => (
        <button
          key={a.id}
          className={a.style === "danger" ? "btn-danger-outline" : undefined}
          disabled={busy !== ""}
          title={a.state ? `Now ${a.state.toLowerCase()}` : undefined}
          onClick={() => void run(a)}
          data-testid="ov-action"
          data-action={a.id}
        >
          {busy === a.id ? `${a.label}…` : a.label}
        </button>
      ))}
    </div>
  );
}

function sectionCount(s: OverviewSection): number | undefined {
  switch (s.kind) {
    case "table":
      return s.table?.rows.length;
    case "labels":
      return s.labels?.length;
    case "text":
      return s.texts?.length;
    default:
      return undefined;
  }
}

interface BodyProps {
  s: OverviewSection;
  target: ObjectRef;
  open: (ref: ObjectRef) => void;
  created?: ObjectRef;
  onResult: (r: ActionResult) => void;
}

function SectionBody({ s, target, open, created, onResult }: BodyProps) {
  switch (s.kind) {
    case "fields":
      return <FieldsView fields={s.fields ?? []} open={open} />;
    case "table":
      return s.table ? <TableView table={s.table} open={open} /> : null;
    case "labels":
      return <LabelsView labels={s.labels ?? []} />;
    case "text":
      return <TextsView texts={s.texts ?? []} />;
    case "related":
      return s.related ? <RelatedSection related={s.related} open={open} created={created} /> : null;
    case "usedBy":
      return s.usedBy ? <UsedBySection key={refKey(s.usedBy)} target={s.usedBy} open={open} /> : null;
    case "owners":
      return s.owners ? <OwnersView s={s.owners} open={open} /> : null;
    case "usage":
      return s.usage ? <UsageView key={refKey(s.usage.ref)} s={s.usage} /> : null;
    case "env":
      return s.env ? <EnvView key={refKey(s.env.ref)} s={s.env} open={open} /> : null;
    case "secret":
      return s.secret ? <SecretView key={refKey(s.secret.ref)} s={s.secret} /> : null;
    case "actions":
      return <ActionsView actions={s.actions ?? []} target={target} onResult={onResult} />;
    default:
      return <div className="ov-note muted">Unknown section kind {s.kind}.</div>;
  }
}

// CoreSections renders the overview sections core built for a detail. An object created by
// an action, such as the Job of Trigger now, is marked in the related list of its kind.
export function CoreSections({ sections, target, open }: { sections: OverviewSection[]; target: ObjectRef; open: (ref: ObjectRef) => void }) {
  const [created, setCreated] = useState<ObjectRef | undefined>();
  const onResult = (r: ActionResult) => r.created && setCreated(r.created);
  return (
    <>
      {sections.map((s, i) => (
        <Section key={`${i}:${s.title}`} title={s.title} collapsible={s.collapsed} count={s.collapsed ? sectionCount(s) : undefined} testId="core-section">
          <SectionBody s={s} target={target} open={open} created={created} onResult={onResult} />
        </Section>
      ))}
    </>
  );
}

// Overview is the detail panel's Overview tab: every section core built, in core's order.
export function Overview({ detail, open }: { detail: Detail; open: (ref: ObjectRef) => void }) {
  return (
    <div className="overview" data-testid="overview">
      <CoreSections key={refKey(detail.ref)} sections={detail.overview ?? []} target={detail.ref} open={open} />
    </div>
  );
}
