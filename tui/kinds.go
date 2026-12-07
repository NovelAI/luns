package tui

import (
	"slices"
	"sort"
	"strings"

	"github.com/NovelAI/luns/core/api"
)

var (
	gvrPods        = api.GVR{Version: "v1", Resource: "pods"}
	gvrNodes       = api.GVR{Version: "v1", Resource: "nodes"}
	gvrNamespaces  = api.GVR{Version: "v1", Resource: "namespaces"}
	gvrJobs        = api.GVR{Group: "batch", Version: "v1", Resource: "jobs"}
	gvrEvents      = api.GVR{Version: "v1", Resource: "events"}
	gvrReplicaSets = api.GVR{Group: "apps", Version: "v1", Resource: "replicasets"}
)

// res is the group/resource key used to select per-kind behaviour.
func res(g api.GVR) string { return g.Group + "/" + g.Resource }

func isPod(g api.GVR) bool       { return res(g) == "/pods" }
func isNode(g api.GVR) bool      { return res(g) == "/nodes" }
func isService(g api.GVR) bool   { return res(g) == "/services" }
func isNamespace(g api.GVR) bool { return res(g) == "/namespaces" }
func isSecret(g api.GVR) bool    { return res(g) == "/secrets" }
func isCronJob(g api.GVR) bool   { return res(g) == "batch/cronjobs" }
func isReplicaSet(g api.GVR) bool {
	return res(g) == "apps/replicasets"
}

func canScale(g api.GVR) bool {
	return slices.Contains([]string{"apps/deployments", "apps/statefulsets", "apps/replicasets"}, res(g))
}

// hasWorkloadLog reports whether l opens the merged log of a kind's pods, as core serves it.
func hasWorkloadLog(g api.GVR) bool {
	return slices.Contains([]string{"apps/deployments", "apps/statefulsets", "apps/daemonsets", "apps/replicasets", "batch/jobs"}, res(g))
}

func canRestart(g api.GVR) bool {
	return slices.Contains([]string{"apps/deployments", "apps/statefulsets", "apps/daemonsets"}, res(g))
}

// drillKind says what Enter opens for a kind: "pods", "jobs", or "" for the YAML detail.
func drillKind(g api.GVR) string {
	switch res(g) {
	case "apps/deployments", "apps/statefulsets", "apps/daemonsets", "apps/replicasets", "batch/jobs", "/services", "/namespaces", "/nodes":
		return "pods"
	case "batch/cronjobs":
		return "jobs"
	}
	return ""
}

// labels holds display names for common kinds, matching the GUI sidebar.
var labels = map[string]string{
	"/nodes": "Nodes", "/pods": "Pods", "apps/deployments": "Deployments", "apps/daemonsets": "Daemon Sets",
	"apps/statefulsets": "Stateful Sets", "apps/replicasets": "Replica Sets", "batch/jobs": "Jobs",
	"batch/cronjobs": "Cron Jobs", "/configmaps": "Config Maps", "/secrets": "Secrets",
	"/resourcequotas": "Resource Quotas", "/limitranges": "Limit Ranges",
	"autoscaling/horizontalpodautoscalers": "HPA", "policy/poddisruptionbudgets": "Pod Disruption Budgets",
	"/services": "Services", "/endpoints": "Endpoints", "discovery.k8s.io/endpointslices": "Endpoint Slices",
	"networking.k8s.io/ingresses": "Ingresses", "networking.k8s.io/networkpolicies": "Network Policies",
	"/persistentvolumeclaims": "Persistent Volume Claims", "/persistentvolumes": "Persistent Volumes",
	"storage.k8s.io/storageclasses": "Storage Classes", "/namespaces": "Namespaces", "/events": "Events",
	"/serviceaccounts": "Service Accounts", "rbac.authorization.k8s.io/roles": "Roles",
	"rbac.authorization.k8s.io/rolebindings": "Role Bindings", "rbac.authorization.k8s.io/clusterroles": "Cluster Roles",
	"rbac.authorization.k8s.io/clusterrolebindings": "Cluster Role Bindings",
}

// kindLabel is the plural display name of a resource.
func kindLabel(g api.GVR, kind string) string {
	if l, ok := labels[res(g)]; ok {
		return l
	}
	if kind == "" {
		return g.Resource
	}
	switch {
	case len(kind) > 1 && strings.HasSuffix(kind, "y") && !strings.ContainsRune("aeiou", rune(kind[len(kind)-2])):
		return kind[:len(kind)-1] + "ies"
	case strings.HasSuffix(kind, "s") || strings.HasSuffix(kind, "x") || strings.HasSuffix(kind, "ch") || strings.HasSuffix(kind, "sh"):
		return kind + "es"
	}
	return kind + "s"
}

// singular is the lower-case kind name used in prompts, such as "pod".
func singular(g api.GVR, kinds []api.ResourceKind) string {
	for _, k := range kinds {
		if k.GVR.Group == g.Group && k.GVR.Resource == g.Resource {
			return strings.ToLower(k.Kind)
		}
	}
	return strings.TrimSuffix(g.Resource, "s")
}

func rank(k api.ResourceKind) int {
	switch {
	case k.GVR.Group == "":
		return 0
	case strings.HasPrefix(k.GVR.Group, "metrics.k8s.io"):
		return 2
	}
	return 1
}

// resolveKind finds a kind by plural name, short name, singular name, or
// plural.group, preferring the core group as core does.
func resolveKind(kinds []api.ResourceKind, name string) (api.ResourceKind, bool) {
	name = strings.ToLower(name)
	plural, group, hasGroup := strings.Cut(name, ".")
	var best *api.ResourceKind
	for i, k := range kinds {
		match := false
		if hasGroup {
			match = k.GVR.Resource == plural && k.GVR.Group == group
		}
		if !match {
			match = k.GVR.Resource == name || strings.ToLower(k.Kind) == name || slices.Contains(k.ShortNames, name)
		}
		if match && (best == nil || rank(k) < rank(*best)) {
			best = &kinds[i]
		}
	}
	if best == nil {
		return api.ResourceKind{}, false
	}
	return *best, true
}

// kindNames lists every name the command line accepts for the given kinds.
func kindNames(kinds []api.ResourceKind) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, k := range kinds {
		if !slices.Contains(k.Verbs, "list") {
			continue
		}
		add(k.GVR.Resource)
		add(strings.ToLower(k.Kind))
		for _, s := range k.ShortNames {
			add(s)
		}
		if k.GVR.Group != "" {
			add(k.GVR.Resource + "." + k.GVR.Group)
		}
	}
	sort.Strings(out)
	return out
}
