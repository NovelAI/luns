import type { GVR, ResourceKind } from "../api/types";

export const PODS: GVR = { group: "", version: "v1", resource: "pods" };

interface Entry {
  group: string;
  resource: string;
  label: string;
}

const e = (group: string, resource: string, label: string): Entry => ({ group, resource, label });

// Sidebar groups, in Lens order. A group with a null title renders its single entry at top level.
export const SIDEBAR: { title: string | null; entries: Entry[] }[] = [
  { title: null, entries: [e("", "nodes", "Nodes")] },
  {
    title: "Workloads",
    entries: [
      e("", "pods", "Pods"),
      e("apps", "deployments", "Deployments"),
      e("apps", "daemonsets", "Daemon Sets"),
      e("apps", "statefulsets", "Stateful Sets"),
      e("apps", "replicasets", "Replica Sets"),
      e("batch", "jobs", "Jobs"),
      e("batch", "cronjobs", "Cron Jobs"),
    ],
  },
  {
    title: "Config",
    entries: [
      e("", "configmaps", "Config Maps"),
      e("", "secrets", "Secrets"),
      e("", "resourcequotas", "Resource Quotas"),
      e("", "limitranges", "Limit Ranges"),
      e("autoscaling", "horizontalpodautoscalers", "HPA"),
      e("policy", "poddisruptionbudgets", "Pod Disruption Budgets"),
    ],
  },
  {
    title: "Network",
    entries: [
      e("", "services", "Services"),
      e("", "endpoints", "Endpoints"),
      e("discovery.k8s.io", "endpointslices", "Endpoint Slices"),
      e("networking.k8s.io", "ingresses", "Ingresses"),
      e("networking.k8s.io", "networkpolicies", "Network Policies"),
    ],
  },
  {
    title: "Storage",
    entries: [
      e("", "persistentvolumeclaims", "Persistent Volume Claims"),
      e("", "persistentvolumes", "Persistent Volumes"),
      e("storage.k8s.io", "storageclasses", "Storage Classes"),
    ],
  },
  { title: null, entries: [e("", "namespaces", "Namespaces")] },
  { title: null, entries: [e("", "events", "Events")] },
  {
    title: "Access Control",
    entries: [
      e("", "serviceaccounts", "Service Accounts"),
      e("rbac.authorization.k8s.io", "roles", "Roles"),
      e("rbac.authorization.k8s.io", "rolebindings", "Role Bindings"),
      e("rbac.authorization.k8s.io", "clusterroles", "Cluster Roles"),
      e("rbac.authorization.k8s.io", "clusterrolebindings", "Cluster Role Bindings"),
    ],
  },
];

// Groups served by Kubernetes itself. Anything else is listed under Custom Resources.
const BUILTIN_GROUPS = new Set([
  "",
  "apps",
  "batch",
  "autoscaling",
  "policy",
  "networking.k8s.io",
  "discovery.k8s.io",
  "storage.k8s.io",
  "rbac.authorization.k8s.io",
  "apiextensions.k8s.io",
  "admissionregistration.k8s.io",
  "apiregistration.k8s.io",
  "coordination.k8s.io",
  "certificates.k8s.io",
  "scheduling.k8s.io",
  "node.k8s.io",
  "flowcontrol.apiserver.k8s.io",
  "events.k8s.io",
  "authentication.k8s.io",
  "authorization.k8s.io",
  "resource.k8s.io",
  "storagemigration.k8s.io",
  "internal.apiserver.k8s.io",
  "metrics.k8s.io",
]);

export function isBuiltinGroup(g: string): boolean {
  return BUILTIN_GROUPS.has(g);
}

const LABELS = new Map<string, string>();
for (const g of SIDEBAR) for (const en of g.entries) LABELS.set(`${en.group}/${en.resource}`, en.label);

// kindLabel is the plural display name of a resource.
export function kindLabel(gvr: GVR, kind?: string): string {
  const l = LABELS.get(`${gvr.group}/${gvr.resource}`);
  if (l) return l;
  return kind ? pluralize(kind) : gvr.resource;
}

function pluralize(kind: string): string {
  if (/[^aeiou]y$/.test(kind)) return kind.slice(0, -1) + "ies";
  if (/(s|x|ch|sh)$/.test(kind)) return kind + "es";
  return kind + "s";
}

export interface SidebarModel {
  groups: { title: string | null; items: { kind: ResourceKind; label: string }[] }[];
  custom: { group: string; items: { kind: ResourceKind; label: string }[] }[];
  other: { kind: ResourceKind; label: string }[];
}

// buildSidebar arranges discovery results into sidebar groups.
export function buildSidebar(kinds: ResourceKind[]): SidebarModel {
  const byKey = new Map<string, ResourceKind>();
  for (const k of kinds) {
    const key = `${k.gvr.group}/${k.gvr.resource}`;
    if (!byKey.has(key)) byKey.set(key, k);
  }
  const used = new Set<string>();
  const groups: SidebarModel["groups"] = [];
  for (const g of SIDEBAR) {
    const items = [];
    for (const en of g.entries) {
      const key = `${en.group}/${en.resource}`;
      const k = byKey.get(key);
      if (!k) continue;
      used.add(key);
      items.push({ kind: k, label: en.label });
    }
    if (items.length) groups.push({ title: g.title, items });
  }
  const custom = new Map<string, { kind: ResourceKind; label: string }[]>();
  const other: { kind: ResourceKind; label: string }[] = [];
  for (const [key, k] of byKey) {
    if (used.has(key)) continue;
    const item = { kind: k, label: pluralize(k.kind) };
    if (isBuiltinGroup(k.gvr.group)) other.push(item);
    else {
      const list = custom.get(k.gvr.group) ?? [];
      list.push(item);
      custom.set(k.gvr.group, list);
    }
  }
  const byLabel = (a: { label: string }, b: { label: string }) => a.label.localeCompare(b.label);
  other.sort(byLabel);
  return {
    groups,
    custom: [...custom.entries()]
      .sort((a, b) => a[0].localeCompare(b[0]))
      .map(([group, items]) => ({ group, items: items.sort(byLabel) })),
    other,
  };
}

// Action availability by resource.
const res = (g: GVR) => `${g.group}/${g.resource}`;
export const canScale = (g: GVR) => ["apps/deployments", "apps/statefulsets", "apps/replicasets"].includes(res(g));
export const canRestart = (g: GVR) => ["apps/deployments", "apps/statefulsets", "apps/daemonsets"].includes(res(g));
export const isPod = (g: GVR) => res(g) === "/pods";
export const isNode = (g: GVR) => res(g) === "/nodes";
export const isService = (g: GVR) => res(g) === "/services";
export const isNamespace = (g: GVR) => res(g) === "/namespaces";

// Workloads whose pods core merges into one log.
const WORKLOAD_ABBREV: Record<string, string> = {
  "apps/deployments": "deploy",
  "apps/statefulsets": "sts",
  "apps/daemonsets": "ds",
  "apps/replicasets": "rs",
  "batch/jobs": "job",
};
export const isWorkload = (g: GVR) => res(g) in WORKLOAD_ABBREV;
// workloadLabel names a workload the way kubectl does, for example deploy/web.
export const workloadLabel = (g: GVR, name: string) => `${WORKLOAD_ABBREV[res(g)] ?? g.resource}/${name}`;
