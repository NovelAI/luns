import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { parse as parseYaml } from "yaml";
import * as P from "../api/protocol";
import type { ApplyResult, DrainStatus, ObjectRef } from "../api/types";
import { client, errText } from "../lib/rpc";
import { getState, useStore } from "../lib/store";
import { YamlEditor } from "./Editor";

export function DialogHost() {
  const dialogs = useStore((s) => s.dialogs);
  return (
    <>
      {dialogs.map((d) => (
        <div key={d.id} className="modal-backdrop" onMouseDown={(e) => e.target === e.currentTarget && d.cancel()}>
          {d.render()}
        </div>
      ))}
    </>
  );
}

export function Modal({ title, children, footer, wide, testId }: { title: ReactNode; children: ReactNode; footer?: ReactNode; wide?: boolean; testId?: string }) {
  return (
    <div className={`modal ${wide ? "modal-wide" : ""}`} role="dialog" data-testid={testId}>
      <div className="modal-title">{title}</div>
      <div className="modal-body">{children}</div>
      {footer && <div className="modal-footer">{footer}</div>}
    </div>
  );
}

// TargetSummary states exactly what an action affects, with the context name prominent.
export function TargetSummary({ refs }: { refs: ObjectRef }) {
  return (
    <table className="target">
      <tbody>
        <tr>
          <th>Context</th>
          <td className="mono target-ctx">{refs.context}</td>
        </tr>
        {refs.namespace && (
          <tr>
            <th>Namespace</th>
            <td className="mono">{refs.namespace}</td>
          </tr>
        )}
        <tr>
          <th>{refs.gvr.resource}</th>
          <td className="mono">{refs.name}</td>
        </tr>
      </tbody>
    </table>
  );
}

export function ConfirmBody({
  title,
  body,
  confirmLabel,
  danger,
  done,
}: {
  title: string;
  body: ReactNode;
  confirmLabel: string;
  danger?: boolean;
  done: (ok: boolean) => void;
}) {
  const btn = useRef<HTMLButtonElement>(null);
  useEffect(() => btn.current?.focus(), []);
  return (
    <Modal
      title={title}
      testId="confirm-dialog"
      footer={
        <>
          <button onClick={() => done(false)}>Cancel</button>
          <button ref={btn} className={danger ? "btn-danger" : "btn-primary"} onClick={() => done(true)}>
            {confirmLabel}
          </button>
        </>
      }
    >
      {body}
    </Modal>
  );
}

// TypedConfirmBody asks the user to type a name before a destructive action.
export function TypedConfirmBody({ title, target, required, confirmLabel, done }: { title: string; target: ObjectRef; required: string; confirmLabel: string; done: (ok: boolean) => void }) {
  const [text, setText] = useState("");
  return (
    <Modal
      title={title}
      testId="confirm-dialog"
      footer={
        <>
          <button onClick={() => done(false)}>Cancel</button>
          <button className="btn-danger" disabled={text !== required} onClick={() => done(true)}>
            {confirmLabel}
          </button>
        </>
      }
    >
      <TargetSummary refs={target} />
      <p>
        Type the name <span className="mono required-text">{required}</span> to confirm:
      </p>
      <input
        autoFocus
        className="mono wide-input"
        data-testid="confirm-name"
        value={text}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => e.key === "Enter" && text === required && done(true)}
      />
    </Modal>
  );
}

export function ProtectedBody({ message, required, done }: { message: string; required: string; done: (v: string | null) => void }) {
  const [text, setText] = useState("");
  return (
    <Modal
      title="Protected target"
      testId="protected-dialog"
      footer={
        <>
          <button onClick={() => done(null)}>Cancel</button>
          <button className="btn-danger" disabled={text !== required} onClick={() => done(text)}>
            Proceed
          </button>
        </>
      }
    >
      <p className="protected-msg">{message}</p>
      <p>
        Type <span className="mono required-text">{required}</span> to proceed:
      </p>
      <input
        autoFocus
        className="mono wide-input"
        value={text}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => e.key === "Enter" && text === required && done(text)}
      />
    </Modal>
  );
}

export function ScaleBody({ target, current, done }: { target: ObjectRef; current: number; done: (v: number | null) => void }) {
  const [n, setN] = useState(String(current));
  const valid = /^\d+$/.test(n);
  return (
    <Modal
      title="Scale"
      testId="scale-dialog"
      footer={
        <>
          <button onClick={() => done(null)}>Cancel</button>
          <button className={Number(n) === 0 ? "btn-danger" : "btn-primary"} disabled={!valid} onClick={() => done(Number(n))}>
            Scale to {valid ? n : "?"}
          </button>
        </>
      }
    >
      <TargetSummary refs={target} />
      <label className="field">
        Replicas (currently {current})
        <input autoFocus type="number" min={0} value={n} onChange={(e) => setN(e.target.value)} onKeyDown={(e) => e.key === "Enter" && valid && done(Number(n))} />
      </label>
    </Modal>
  );
}

export interface PortChoice {
  port: number;
  label: string;
}

export function PortForwardBody({ target, ports, done }: { target: ObjectRef; ports: PortChoice[]; done: (v: { remote: number; local: number } | null) => void }) {
  const [remote, setRemote] = useState(ports[0] ? String(ports[0].port) : "");
  const [local, setLocal] = useState("0");
  const valid = /^\d+$/.test(remote) && Number(remote) > 0 && /^\d+$/.test(local);
  return (
    <Modal
      title="Port-forward"
      testId="pf-dialog"
      footer={
        <>
          <button onClick={() => done(null)}>Cancel</button>
          <button className="btn-primary" disabled={!valid} onClick={() => done({ remote: Number(remote), local: Number(local) })}>
            Start
          </button>
        </>
      }
    >
      <TargetSummary refs={target} />
      {ports.length > 0 && (
        <div className="port-choices">
          {ports.map((p) => (
            <button key={p.port + p.label} className={String(p.port) === remote ? "chip chip-on" : "chip"} onClick={() => setRemote(String(p.port))}>
              {p.label}
            </button>
          ))}
        </div>
      )}
      <label className="field">
        Remote port
        <input value={remote} onChange={(e) => setRemote(e.target.value)} />
      </label>
      <label className="field">
        Local port (0 picks a free port)
        <input value={local} onChange={(e) => setLocal(e.target.value)} />
      </label>
    </Modal>
  );
}

const drainClass: Record<string, string> = {
  Pending: "pending",
  Evicting: "pending",
  Blocked: "warn",
  Evicted: "ok",
  Skipped: "done",
  Failed: "error",
};

export function DrainBody({ context, node, id, done }: { context: string; node: string; id: string; done: (v: null) => void }) {
  const [st, setSt] = useState<DrainStatus | null>(null);
  useEffect(
    () =>
      client.on("drain", (ev) => {
        if (ev.drain?.id === id) setSt({ ...ev.drain, pods: ev.drain.pods ?? [] });
      }),
    [id],
  );
  const finished = st?.done ?? false;
  return (
    <Modal
      title={`Drain ${node}`}
      wide
      testId="drain-dialog"
      footer={
        <>
          {!finished && (
            <button className="btn-danger" onClick={() => void client.call(P.MCancelDrain, { id }).catch(() => {})}>
              Cancel drain
            </button>
          )}
          <button onClick={() => done(null)}>{finished ? "Close" : "Hide"}</button>
        </>
      }
    >
      <p>
        Context <span className="target-context">{context}</span>, node <span className="mono">{node}</span>:{" "}
        {st ? (finished ? (st.error ? "failed" : "done") : "draining") : "starting"}
      </p>
      {st?.error && (
        <div className="error-box">
          {st.error.message}
          {st.error.detail && <pre>{st.error.detail}</pre>}
        </div>
      )}
      <div className="drain-list">
        {(st?.pods ?? []).map((p) => (
          <div key={p.namespace + "/" + p.pod} className="drain-row">
            <span className={`st-${drainClass[p.state] ?? "neutral"} drain-state`}>{p.state}</span>
            <span className="mono">
              {p.namespace}/{p.pod}
            </span>
            <span className="drain-msg">{p.message}</span>
          </div>
        ))}
        {st && st.pods.length === 0 && <div className="muted">No pods to evict.</div>}
      </div>
    </Modal>
  );
}

const CREATE_TEMPLATE = `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  namespace: default
data:
  key: value
`;

export function CreateBody({ contexts, initialContext, done, onCreate }: {
  contexts: string[];
  initialContext: string;
  done: (v: null) => void;
  onCreate: (context: string, manifest: string) => Promise<ApplyResult | null>;
}) {
  const [ctx, setCtx] = useState(initialContext);
  const [text, setText] = useState(CREATE_TEMPLATE);
  const [err, setErr] = useState<{ message: string; detail?: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const schemaFor = useMemo(() => {
    let obj: { apiVersion?: unknown; kind?: unknown } | null = null;
    try {
      obj = parseYaml(text);
    } catch {
      return undefined;
    }
    if (!obj || typeof obj.apiVersion !== "string" || typeof obj.kind !== "string") return undefined;
    const [group, version] = obj.apiVersion.includes("/") ? obj.apiVersion.split("/") : ["", obj.apiVersion];
    const k = getState().resources[ctx]?.list?.find((r) => r.kind === obj!.kind && r.gvr.group === group);
    return k ? { context: ctx, gvr: { ...k.gvr, version } } : undefined;
  }, [text, ctx]);
  const submit = async () => {
    setBusy(true);
    setErr(null);
    try {
      const r = await onCreate(ctx, text);
      if (r === null) return;
      if (r.ok) done(null);
      else setErr(r.error ?? { message: "create failed" });
    } catch (e) {
      setErr({ message: errText(e) });
    } finally {
      setBusy(false);
    }
  };
  return (
    <Modal
      title="Create from YAML"
      wide
      testId="create-dialog"
      footer={
        <>
          <button onClick={() => done(null)}>Cancel</button>
          <button className="btn-primary" disabled={busy || !ctx} onClick={() => void submit()} data-testid="create-submit">
            {busy ? "Creating…" : "Create"}
          </button>
        </>
      }
    >
      <label className="field field-inline">
        Context
        <select value={ctx} onChange={(e) => setCtx(e.target.value)}>
          {contexts.map((c) => (
            <option key={c}>{c}</option>
          ))}
        </select>
      </label>
      {err && (
        <div className="error-box" data-testid="create-error">
          {err.message}
          {err.detail && <pre>{err.detail}</pre>}
        </div>
      )}
      <div className="create-editor">
        <YamlEditor value={text} readOnly={false} onChange={setText} schemaFor={schemaFor} testId="create-editor" />
      </div>
    </Modal>
  );
}
