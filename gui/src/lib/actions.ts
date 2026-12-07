// User actions on objects. Each one confirms as needed and handles Protected errors
// by asking for the exact text core requires.
import { createElement as h } from "react";
import { parse as parseYaml } from "yaml";
import * as P from "../api/protocol";
import type { ActionResult, ApplyResult, DrainID, ObjectRef, OverviewAction, PortForwardID, Row } from "../api/types";
import {
  ConfirmBody,
  CreateBody,
  DrainBody,
  PortForwardBody,
  ProtectedBody,
  ScaleBody,
  TargetSummary,
  TypedConfirmBody,
  type PortChoice,
} from "../components/Dialogs";
import { isPod, isWorkload } from "./kinds";
import { client, errText, RpcError } from "./rpc";
import { activeTab, getState, openDialog, openDock, toast } from "./store";

export function askProtected(message: string, required: string): Promise<string | null> {
  return openDialog<string | null>((done) => h(ProtectedBody, { message, required, done }), null);
}

// withProtected runs fn without confirmation first, then again with the typed text if core requires it.
export async function withProtected<T>(fn: (confirm: string) => Promise<T>): Promise<T | undefined> {
  try {
    return await fn("");
  } catch (e) {
    if (e instanceof RpcError && e.kind === "Protected") {
      const typed = await askProtected(e.message, e.detail ?? "");
      if (typed === null) return undefined;
      return await fn(typed);
    }
    throw e;
  }
}

// applyWithProtected is withProtected for create and edit, which report errors in ApplyResult.
export async function applyWithProtected(fn: (confirm: string) => Promise<ApplyResult>): Promise<ApplyResult | null> {
  const r = await fn("");
  if (r.error?.kind === "Protected") {
    const typed = await askProtected(r.error.message, r.error.detail ?? "");
    if (typed === null) return null;
    return fn(typed);
  }
  return r;
}

function confirm(title: string, body: ReturnType<typeof h>, confirmLabel: string, danger = true): Promise<boolean> {
  return openDialog<boolean>((done) => h(ConfirmBody, { title, body, confirmLabel, danger, done }), false);
}

function report(label: string, p: Promise<unknown>): Promise<void> {
  return p.then(
    (v) => {
      if (v !== undefined) toast("info", label);
    },
    (e) => toast("error", `${label} failed`, e instanceof RpcError ? [e.message, e.detail].filter(Boolean).join("\n") : errText(e)),
  );
}

const desc = (r: ObjectRef) => `${r.gvr.resource} ${r.namespace ? r.namespace + "/" : ""}${r.name}`;

// deleteObject confirms plainly for a Pod, which its controller recreates, and asks
// for the object's name for every other kind. Core adds the protected check on top.
export async function deleteObject(ref: ObjectRef): Promise<void> {
  const ok = isPod(ref.gvr)
    ? await confirm("Delete", h(TargetSummary, { refs: ref }), "Delete")
    : await openDialog<boolean>((done) => h(TypedConfirmBody, { title: "Delete", target: ref, required: ref.name, confirmLabel: "Delete", done }), false);
  if (!ok) return;
  await report(`Deleted ${desc(ref)}`, withProtected((c) => client.call(P.MDelete, { ref, confirm: c })));
}

export async function scaleObject(ref: ObjectRef, current: number): Promise<void> {
  const n = await openDialog<number | null>((done) => h(ScaleBody, { target: ref, current, done }), null);
  if (n === null) return;
  await report(`Scaled ${desc(ref)} to ${n}`, withProtected((c) => client.call(P.MScale, { ref, replicas: n, confirm: c })));
}

export function restartObject(ref: ObjectRef): Promise<void> {
  return report(`Restarted ${desc(ref)}`, client.call(P.MRestart, { ref }));
}

export async function evictPod(ref: ObjectRef): Promise<void> {
  const ok = await confirm(
    "Evict pod",
    h("div", null, h(TargetSummary, { refs: ref }), h("p", null, "The pod is evicted through the eviction API. A PodDisruptionBudget can refuse it.")),
    "Evict",
  );
  if (!ok) return;
  return report(`Evicted ${desc(ref)}`, withProtected((c) => client.call(P.MEvict, { ref, confirm: c })));
}

// runOverviewAction runs an action of a core overview section, after a confirmation when the
// action asks for one, and reports core's message. It returns the result, or undefined when
// the user cancelled or the action failed.
export async function runOverviewAction(ref: ObjectRef, a: OverviewAction): Promise<ActionResult | undefined> {
  if (a.confirm && !(await confirm(a.label, h(TargetSummary, { refs: ref }), a.label, a.style === "danger"))) return undefined;
  try {
    const r = await withProtected((c) => client.call<ActionResult>(P.MRunOverviewAction, { ref, action: a.id, confirm: c }));
    if (r) toast("info", r.message.charAt(0).toUpperCase() + r.message.slice(1));
    return r;
  } catch (e) {
    toast("error", `${a.label} failed`, e instanceof RpcError ? [e.message, e.detail].filter(Boolean).join("\n") : errText(e));
    return undefined;
  }
}

export function cordonNode(context: string, node: string, cordon: boolean): Promise<void> {
  return report(`${cordon ? "Cordoned" : "Uncordoned"} ${node}`, client.call(P.MCordon, { context, node, cordon }));
}

export async function drainNode(context: string, node: string): Promise<void> {
  const ok = await confirm(
    "Drain node",
    h("div", null, h(TargetSummary, { refs: { context, gvr: { group: "", version: "v1", resource: "nodes" }, name: node } }), h("p", null, "The node is cordoned and every pod except DaemonSet and mirror pods is evicted.")),
    "Drain",
  );
  if (!ok) return;
  try {
    const id = await withProtected((c) => client.call<DrainID>(P.MDrain, { context, node, confirm: c }));
    if (!id) return;
    await openDialog<null>((done) => h(DrainBody, { context, node, id, done }), null);
  } catch (e) {
    toast("error", "Drain failed", errText(e));
  }
}

// portsFromYaml lists candidate remote ports from a pod or service manifest.
export function portsFromYaml(yaml: string, isService: boolean): PortChoice[] {
  let obj: Record<string, unknown> | null = null;
  try {
    obj = parseYaml(yaml);
  } catch {
    return [];
  }
  const spec = (obj?.spec ?? {}) as Record<string, unknown>;
  const out: PortChoice[] = [];
  if (isService) {
    for (const p of (spec.ports ?? []) as { port?: number; name?: string; protocol?: string }[]) {
      if (p.port) out.push({ port: p.port, label: `${p.port}${p.name ? ` (${p.name})` : ""}` });
    }
  } else {
    for (const c of (spec.containers ?? []) as { name?: string; ports?: { containerPort?: number; name?: string }[] }[]) {
      for (const p of c.ports ?? []) {
        if (p.containerPort) out.push({ port: p.containerPort, label: `${p.containerPort} ${c.name}${p.name ? `/${p.name}` : ""}` });
      }
    }
  }
  return out;
}

export async function startPortForward(ref: ObjectRef, ports: PortChoice[]): Promise<void> {
  const v = await openDialog<{ remote: number; local: number } | null>((done) => h(PortForwardBody, { target: ref, ports, done }), null);
  if (!v) return;
  try {
    await client.call<PortForwardID>(P.MStartPortForward, { spec: { target: ref, remotePort: v.remote, localPort: v.local } });
    toast("info", `Port-forward to ${ref.name}:${v.remote} started. See Port-forwards in the status bar.`);
  } catch (e) {
    toast("error", "Port-forward failed", errText(e));
  }
}

// openLogs opens a log in the dock. A workload log merges every container of its pods, so it takes no container.
export function openLogs(ref: ObjectRef, container: string): void {
  openDock({ type: "log", ref, container: isWorkload(ref.gvr) ? "" : container });
}

// hasLogs reports whether a table row offers Logs.
export function hasLogs(ref: ObjectRef): boolean {
  return isPod(ref.gvr) || isWorkload(ref.gvr);
}

// openRowLogs opens the log of a table row: a pod's first regular container, or a workload's merged log.
export function openRowLogs(row: Row): void {
  const cs = row.cells.find((c) => c.k === "Containers")?.cs ?? [];
  openLogs(row.ref, cs.find((c) => !c.init)?.name ?? cs[0]?.name ?? "");
}

export function openShell(ref: ObjectRef, container: string): void {
  openDock({ type: "exec", ref, container });
}

export async function createFromYaml(): Promise<void> {
  const s = getState();
  const contexts = s.contexts.map((c) => c.name);
  const initial = activeTab(s)?.context ?? contexts[0] ?? "";
  await openDialog<null>(
    (done) =>
      h(CreateBody, {
        contexts,
        initialContext: initial,
        done,
        onCreate: async (context, manifest) => {
          const r = await client.call<ApplyResult>(P.MCreate, { context, manifest });
          if (r?.ok) toast("info", `Created ${r.result ? `${r.result.kind} ${r.result.ref.namespace ? r.result.ref.namespace + "/" : ""}${r.result.ref.name}` : "object"}`);
          return r;
        },
      }),
    null,
  );
}
