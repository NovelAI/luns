// Package api holds the data types exchanged between core and its frontends.
// The sidecar sends these types over the wire as JSON, and tygo generates the
// TypeScript definitions for the GUI from this package.
package api

import "time"

// ClusterState is the connection state of one kubeconfig context.
type ClusterState string

const (
	ClusterIdle        ClusterState = "Idle"
	ClusterConnecting  ClusterState = "Connecting"
	ClusterAuthWaiting ClusterState = "AuthWaiting"
	ClusterReady       ClusterState = "Ready"
	ClusterDegraded    ClusterState = "Degraded"
	ClusterFailed      ClusterState = "Failed"
)

// ErrorKind classifies a failure so frontends can present it.
type ErrorKind string

const (
	ErrNone        ErrorKind = ""
	ErrAuth        ErrorKind = "Auth"
	ErrForbidden   ErrorKind = "Forbidden"
	ErrUnreachable ErrorKind = "Unreachable"
	ErrServer      ErrorKind = "Server"
	ErrNotFound    ErrorKind = "NotFound"
	ErrConflict    ErrorKind = "Conflict"
	ErrInvalid     ErrorKind = "Invalid"
	ErrProtected   ErrorKind = "Protected"
	ErrInternal    ErrorKind = "Internal"
)

// Error is a classified error with the original error text.
type Error struct {
	Kind    ErrorKind `json:"kind"`
	Message string    `json:"message"`
	// Detail holds extra text such as exec plugin stderr.
	Detail string `json:"detail,omitempty"`
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return string(e.Kind) + ": " + e.Message + "\n" + e.Detail
	}
	return string(e.Kind) + ": " + e.Message
}

// ContextInfo describes one kubeconfig context and its connection state.
type ContextInfo struct {
	Name string `json:"name"`
	// Short is a short name for tabs and the hotbar: the config alias if one
	// is set, else a name derived from Name. It is Name when the config sets
	// fullContextNames. Short names are unique.
	Short     string       `json:"short"`
	Cluster   string       `json:"cluster"`
	Server    string       `json:"server"`
	Namespace string       `json:"namespace,omitempty"`
	State     ClusterState `json:"state"`
	Error     *Error       `json:"error,omitempty"`
	// RetryAt is set in the Failed state when an automatic retry is scheduled.
	RetryAt *time.Time `json:"retryAt,omitempty"`
	// AuthMessage is set in the AuthWaiting state, for example "Waiting for browser login".
	AuthMessage   string `json:"authMessage,omitempty"`
	ServerVersion string `json:"serverVersion,omitempty"`
}

// GVR identifies a resource type.
type GVR struct {
	Group    string `json:"group"`
	Version  string `json:"version"`
	Resource string `json:"resource"`
}

func (g GVR) String() string {
	if g.Group == "" {
		return g.Version + "/" + g.Resource
	}
	return g.Group + "/" + g.Version + "/" + g.Resource
}

// ResourceKind is one listable resource type from discovery.
type ResourceKind struct {
	GVR        GVR      `json:"gvr"`
	Kind       string   `json:"kind"`
	Namespaced bool     `json:"namespaced"`
	Verbs      []string `json:"verbs"`
	ShortNames []string `json:"shortNames,omitempty"`
	// Listable is false when the RBAC check shows the user cannot list this kind.
	Listable bool `json:"listable"`
	// Curated is true when core has hand-written columns for this kind.
	Curated bool `json:"curated"`
}

// ObjectRef points at one object in one cluster.
type ObjectRef struct {
	Context   string `json:"context"`
	GVR       GVR    `json:"gvr"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// CellKind is the type of a table cell.
type CellKind string

const (
	CellText       CellKind = "Text"
	CellNumber     CellKind = "Number"
	CellAge        CellKind = "Age"
	CellStatus     CellKind = "Status"
	CellLink       CellKind = "Link"
	CellContainers CellKind = "Containers"
	// CellQuantity is a number with a unit, such as CPU or memory usage. Text
	// holds the formatted value and Number the value in base units, which sorts.
	CellQuantity CellKind = "Quantity"
)

// StatusClass selects the colour of a status cell or container state.
type StatusClass string

const (
	StatusNeutral StatusClass = "neutral"
	StatusOK      StatusClass = "ok"
	StatusWarn    StatusClass = "warn"
	StatusError   StatusClass = "error"
	StatusPending StatusClass = "pending"
	StatusDone    StatusClass = "done"
)

// ContainerState is one entry of a Containers cell.
type ContainerState struct {
	Name  string      `json:"name"`
	State string      `json:"state"`
	Class StatusClass `json:"class"`
	Init  bool        `json:"init,omitempty"`
}

// Cell is one table cell. Which fields are set depends on Kind.
type Cell struct {
	Kind       CellKind         `json:"k"`
	Text       string           `json:"t,omitempty"`
	Number     int64            `json:"n,omitempty"`
	Time       *time.Time       `json:"ts,omitempty"`
	Class      StatusClass      `json:"c,omitempty"`
	Link       *ObjectRef       `json:"l,omitempty"`
	Containers []ContainerState `json:"cs,omitempty"`
}

// Column describes one table column.
type Column struct {
	Name string   `json:"name"`
	Kind CellKind `json:"kind"`
	// Width is a suggested width in characters.
	Width int `json:"width,omitempty"`
	// Wide marks secondary columns: shown by default, hidden by the GUI column menu or the TUI w key, and skipped by search.
	Wide bool `json:"wide,omitempty"`
}

// Highlight is the colour and protection applied by a config rule.
type Highlight struct {
	Color     string `json:"color"`
	Protected bool   `json:"protected"`
}

// Row is one table row.
type Row struct {
	Key       string     `json:"key"`
	Ref       ObjectRef  `json:"ref"`
	Cells     []Cell     `json:"cells"`
	Highlight *Highlight `json:"highlight,omitempty"`
	// OwnerUIDs holds the UIDs from the object's ownerReferences, for
	// ViewSpec.OwnerUID. It is not sent to the GUI.
	OwnerUIDs []string `json:"-"`
}

// ViewState is the loading state of a view.
type ViewState string

const (
	ViewConnecting  ViewState = "Connecting"
	ViewAuthWaiting ViewState = "AuthWaiting"
	ViewLoading     ViewState = "Loading"
	ViewSynced      ViewState = "Synced"
	ViewStale       ViewState = "Stale"
	ViewFailed      ViewState = "Failed"
)

// SortSpec selects the sort column and direction. An empty Column selects the
// kind's default sort: Events by Last Seen, every other kind by Age, newest
// first. Age columns sort newest first when Desc is false.
type SortSpec struct {
	Column string `json:"column"`
	Desc   bool   `json:"desc"`
	// Default is true in ViewStatus.Sort when the kind's default sort applies.
	// It is ignored in a ViewSpec.
	Default bool `json:"default,omitempty"`
}

// SearchSpec is a search over visible columns.
type SearchSpec struct {
	Query         string `json:"query"`
	CaseSensitive bool   `json:"caseSensitive"`
	Regex         bool   `json:"regex"`
	// Inverse keeps the rows or log lines that do not match.
	Inverse bool `json:"inverse,omitempty"`
}

// ViewSpec defines a view.
type ViewSpec struct {
	Context string `json:"context"`
	GVR     GVR    `json:"gvr"`
	// Namespaces filters rows. Empty means all namespaces.
	Namespaces    []string `json:"namespaces,omitempty"`
	LabelSelector string   `json:"labelSelector,omitempty"`
	// FieldSelector is passed to the server with the label selector, for example spec.nodeName=node-1.
	FieldSelector string `json:"fieldSelector,omitempty"`
	// OwnerUID keeps only rows whose ownerReferences include this UID, for
	// example the ReplicaSets of one Deployment or the Jobs of one CronJob.
	OwnerUID string `json:"ownerUID,omitempty"`
	// Faults keeps only rows with a cell or container state in the warn or error class.
	Faults bool       `json:"faults,omitempty"`
	Sort   SortSpec   `json:"sort"`
	Search SearchSpec `json:"search"`
}

// ViewID identifies an open view.
type ViewID string

// Progress reports initial list progress. Total is 0 when unknown.
type Progress struct {
	Loaded int `json:"loaded"`
	Total  int `json:"total"`
}

// ViewStatus is the full status of a view.
type ViewStatus struct {
	ID ViewID `json:"id"`
	// Seq orders statuses: a frontend ignores a status whose Seq is not above the last one it applied,
	// because statuses can reach it out of order (for example a resent status after a newer event).
	Seq        uint64     `json:"seq"`
	State      ViewState  `json:"state"`
	Progress   Progress   `json:"progress"`
	Error      *Error     `json:"error,omitempty"`
	StaleSince *time.Time `json:"staleSince,omitempty"`
	Columns    []Column   `json:"columns"`
	// Sort is the sort in effect: the view's sort, or the kind's default when
	// the view's sort column is empty. Frontends draw the sort marker from it.
	Sort SortSpec `json:"sort"`
}

// Window is a range of rows from a view.
type Window struct {
	ID      ViewID `json:"id"`
	Version uint64 `json:"version"`
	Total   int    `json:"total"`
	Offset  int    `json:"offset"`
	Rows    []Row  `json:"rows"`
}

// Detail is the full object behind a detail view.
type Detail struct {
	Ref ObjectRef `json:"ref"`
	// YAML is the object with managedFields removed.
	YAML            string `json:"yaml"`
	ResourceVersion string `json:"resourceVersion"`
	Kind            string `json:"kind"`
	UID             string `json:"uid"`
	// Containers lists container names for pods, for logs and exec.
	Containers     []string `json:"containers,omitempty"`
	InitContainers []string `json:"initContainers,omitempty"`
	Deleted        bool     `json:"deleted,omitempty"`
	// Owners lists the object's owner references in their original order.
	Owners []OwnerRef `json:"owners,omitempty"`
	// Selector is the label selector of a Deployment, StatefulSet, DaemonSet,
	// ReplicaSet, Job, or Service, in the form a view's LabelSelector takes.
	// It is empty for other kinds and for a Service without a selector.
	Selector string `json:"selector,omitempty"`
	// Overview holds the sections of the overview, in display order. core
	// builds them from the object alone, so they cost no API calls.
	Overview []OverviewSection `json:"overview,omitempty"`
}

// SectionKind selects the payload of an overview section and how frontends render it.
type SectionKind string

const (
	SectionFields  SectionKind = "fields"  // label and value rows, in Fields
	SectionTable   SectionKind = "table"   // columns and rows of cells, in Table
	SectionLabels  SectionKind = "labels"  // key and value chips, in Labels
	SectionText    SectionKind = "text"    // named text blocks with a copy action, in Texts
	SectionRelated SectionKind = "related" // a live view of related objects, in Related
	SectionUsedBy  SectionKind = "usedBy"  // the object to pass to Core.UsedBy, in UsedBy
	SectionOwners  SectionKind = "owners"  // owner references, with the chain from Core.OwnerChain, in Owners
	SectionEnv     SectionKind = "env"     // per-container environment, resolved through Core.PodEnv, in Env
	SectionSecret  SectionKind = "secret"  // a Secret's keys without values, revealed through Core.SecretData, in Secret
	SectionUsage   SectionKind = "usage"   // requests and limits, with usage from Core.PodMetrics, in Usage
	SectionActions SectionKind = "actions" // buttons that Core.RunOverviewAction runs, in Actions
)

// OverviewSection is one section of a detail overview. The payload field
// that matches Kind is set; the others are empty.
type OverviewSection struct {
	Title string      `json:"title"`
	Kind  SectionKind `json:"kind"`
	// Collapsed asks the frontend to show the section folded at first, as for annotations.
	Collapsed bool             `json:"collapsed,omitempty"`
	Fields    []OverviewField  `json:"fields,omitempty"`
	Table     *OverviewTable   `json:"table,omitempty"`
	Labels    []KeyValue       `json:"labels,omitempty"`
	Texts     []TextBlock      `json:"texts,omitempty"`
	Related   *RelatedView     `json:"related,omitempty"`
	UsedBy    *ObjectRef       `json:"usedBy,omitempty"`
	Owners    *OwnersSection   `json:"owners,omitempty"`
	Env       *EnvSection      `json:"env,omitempty"`
	Secret    *SecretSection   `json:"secret,omitempty"`
	Usage     *UsageSection    `json:"usage,omitempty"`
	Actions   []OverviewAction `json:"actions,omitempty"`
}

// OwnersSection is the payload of an owners section. Owners holds the
// object's owner references; a frontend shows them at once and replaces
// them with Core.OwnerChain(Ref), which follows controlling owners to the top.
type OwnersSection struct {
	Ref    ObjectRef  `json:"ref"`
	Owners []OwnerRef `json:"owners"`
}

// EnvSection is the payload of an env section: the environment of each
// container of a pod, init containers first, as the pod spec states it.
// ConfigMap values are not read and envFrom sources are not expanded, so each
// ContainerEnv has Resolved false; a frontend replaces it with
// Core.PodEnv(Ref, container) when it loads. Secret values are never
// included; Core.SecretValue reads one when the user reveals it.
type EnvSection struct {
	Ref        ObjectRef      `json:"ref"`
	Containers []ContainerEnv `json:"containers"`
}

// SecretSection is the payload of a secret section: the keys of a Secret
// with their sizes, without values. Core.SecretData(Ref) reads the values
// when the user reveals or copies one.
type SecretSection struct {
	Ref  ObjectRef   `json:"ref"`
	Type string      `json:"type"`
	Keys []SecretKey `json:"keys"`
}

// SecretKey is one key of a Secret. Size is the decoded length in bytes.
type SecretKey struct {
	Key    string `json:"key"`
	Size   int    `json:"size"`
	Binary bool   `json:"binary,omitempty"`
}

// UsageSection is the payload of a usage section: the requests and limits of
// each container of a pod, init containers first. A frontend loads current
// usage with Core.PodMetrics(Ref).
type UsageSection struct {
	Ref        ObjectRef            `json:"ref"`
	Containers []ContainerResources `json:"containers"`
}

// ActionStyle selects how a frontend draws an action button.
type ActionStyle string

const (
	ActionNormal ActionStyle = "normal"
	ActionDanger ActionStyle = "danger"
)

// OverviewAction is one button of an actions section. Core.RunOverviewAction
// runs it by ID. Actions that toggle a state, such as Suspend and Resume,
// appear as the one that applies to the current state.
type OverviewAction struct {
	ID    string      `json:"id"`
	Label string      `json:"label"`
	Style ActionStyle `json:"style"`
	// State is the current state that the action changes, such as Active for
	// Suspend; empty for actions without one.
	State string `json:"state,omitempty"`
	// Confirm asks the frontend for a yes or no confirmation before running.
	// The protected-namespace confirmation is separate and comes from core as
	// an ErrProtected error.
	Confirm bool `json:"confirm,omitempty"`
	// Key is the TUI key that runs the action on a detail page.
	Key string `json:"key,omitempty"`
}

// ActionResult is the outcome of Core.RunOverviewAction.
type ActionResult struct {
	// Message describes what happened, such as "created job nightly-manual-x2b4c".
	Message string `json:"message"`
	// Created points at an object the action created, such as the Job of Trigger now.
	Created *ObjectRef `json:"created,omitempty"`
}

// OverviewField is one label and value row of a fields section.
type OverviewField struct {
	Label string `json:"label"`
	Value string `json:"value"`
	// Class colours the value; empty means plain text.
	Class StatusClass `json:"class,omitempty"`
	// Link points at the object the value names, with its GVR resolved
	// through discovery. It is nil when the value names no object or the
	// cluster does not serve the kind.
	Link *ObjectRef `json:"link,omitempty"`
	// Time is set when the value is a timestamp; Value then holds it in RFC 3339
	// form, and a frontend may render an age instead.
	Time *time.Time `json:"time,omitempty"`
}

// OverviewTable is the payload of a table section. Each row has one cell per column.
type OverviewTable struct {
	Columns []string         `json:"columns"`
	Rows    [][]OverviewCell `json:"rows"`
}

// OverviewCell is one cell of an overview table. Class, Link, and Time
// follow OverviewField.
type OverviewCell struct {
	Text  string      `json:"text"`
	Class StatusClass `json:"class,omitempty"`
	Link  *ObjectRef  `json:"link,omitempty"`
	Time  *time.Time  `json:"time,omitempty"`
}

// KeyValue is one chip of a labels section. An empty Value renders the key
// alone, as for finalizers and selector expressions.
type KeyValue struct {
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
}

// TextBlock is one named text of a text section, such as a ConfigMap key.
// Frontends offer a copy action for each block.
type TextBlock struct {
	Name string `json:"name"`
	Text string `json:"text"`
	// Binary is true for binary data; Text is then empty and Size holds the length.
	Binary bool `json:"binary,omitempty"`
	// Size is the length of the data in bytes.
	Size int `json:"size"`
}

// RelatedView is the payload of a related section: a view the frontend opens
// with OpenView, so the list updates live.
type RelatedView struct {
	Spec ViewSpec `json:"spec"`
	// Columns names the view columns to show, in order. Columns the view does
	// not have are skipped; an empty list shows every column.
	Columns []string `json:"columns,omitempty"`
}

// UsageKind says how a pod or workload references an object.
type UsageKind string

const (
	UsageEnv                 UsageKind = "env"                 // an env entry's configMapKeyRef or secretKeyRef
	UsageEnvFrom             UsageKind = "envFrom"             // an envFrom source
	UsageVolume              UsageKind = "volume"              // a configMap, secret, or persistentVolumeClaim volume
	UsageProjectedVolume     UsageKind = "projectedVolume"     // a source of a projected volume
	UsageImagePullSecret     UsageKind = "imagePullSecret"     // spec.imagePullSecrets
	UsageServiceAccountName  UsageKind = "serviceAccountName"  // spec.serviceAccountName, "default" when unset
	UsageVolumeClaimTemplate UsageKind = "volumeClaimTemplate" // a StatefulSet claim template that names the PVC
)

// Usage is one reference from a pod or workload to an object.
type Usage struct {
	Kind UsageKind `json:"kind"`
	// Container is set for env and envFrom references, and for volumes the
	// container mounts; init and ephemeral containers count.
	Container string `json:"container,omitempty"`
	// Name is the env variable, volume, or claim template name.
	Name string `json:"name,omitempty"`
	// Key is the referenced key of an env reference or of a volume item.
	Key string `json:"key,omitempty"`
}

// UsedByEntry is one pod or workload that references the object.
type UsedByEntry struct {
	Ref  ObjectRef `json:"ref"`
	Kind string    `json:"kind"`
	// Owner is the controlling owner, so that frontends can group pods under
	// their workload. It is nil for objects without a controller.
	Owner  *OwnerRef `json:"owner,omitempty"`
	Usages []Usage   `json:"usages"`
}

// UsedByError reports a kind that could not be listed, for example because
// the user may not list it. The other kinds are still reported.
type UsedByError struct {
	Kind  string `json:"kind"`
	GVR   GVR    `json:"gvr"`
	Error Error  `json:"error"`
}

// UsedByResult lists the pods and pod-template-bearing workloads of a
// namespace that reference a ConfigMap, Secret, PersistentVolumeClaim, or
// ServiceAccount. Entries are sorted by kind, in the order Pod, Deployment,
// StatefulSet, DaemonSet, ReplicaSet, Job, CronJob, then by name.
type UsedByResult struct {
	Ref     ObjectRef     `json:"ref"`
	Entries []UsedByEntry `json:"entries"`
	Errors  []UsedByError `json:"errors,omitempty"`
}

// OwnerRef is one owner reference of an object, resolved to a resource
// through discovery so that a frontend can open the owner's detail.
type OwnerRef struct {
	// Ref points at the owner. Its GVR is empty when discovery does not know the kind.
	Ref        ObjectRef `json:"ref"`
	APIVersion string    `json:"apiVersion"`
	Kind       string    `json:"kind"`
	UID        string    `json:"uid"`
	Controller bool      `json:"controller"`
	// Resolved is false when the kind is not served by the cluster.
	Resolved bool `json:"resolved"`
}

// ContainerResources holds the requests and limits of one container from the pod spec.
type ContainerResources struct {
	Name string `json:"name"`
	Init bool   `json:"init,omitempty"`
	// Requests and Limits map resource names to quantities as written in the spec.
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
	// The CPU and memory values parsed from Requests and Limits, 0 when unset.
	CPURequestMilli    int64 `json:"cpuRequestMilli,omitempty"`
	CPULimitMilli      int64 `json:"cpuLimitMilli,omitempty"`
	MemoryRequestBytes int64 `json:"memoryRequestBytes,omitempty"`
	MemoryLimitBytes   int64 `json:"memoryLimitBytes,omitempty"`
}

// PodMetrics is the current CPU and memory usage of a pod's containers from
// metrics.k8s.io. When the cluster does not serve the metrics API, or has no
// sample for the pod yet, Available is false and Reason says why.
type PodMetrics struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	// Timestamp and Window describe the sample, as reported by metrics-server.
	Timestamp  *time.Time       `json:"timestamp,omitempty"`
	Window     string           `json:"window,omitempty"`
	Containers []ContainerUsage `json:"containers"`
}

// ContainerUsage is the usage of one container.
type ContainerUsage struct {
	Name        string `json:"name"`
	CPUMilli    int64  `json:"cpuMilli"`
	MemoryBytes int64  `json:"memoryBytes"`
}

// EnvSource says where an environment variable's value comes from.
type EnvSource string

const (
	EnvValue         EnvSource = "Value"         // a literal value
	EnvConfigMap     EnvSource = "ConfigMap"     // a ConfigMap key; Value holds the resolved value
	EnvSecret        EnvSource = "Secret"        // a Secret key; the value is never included
	EnvField         EnvSource = "Field"         // a pod field reference
	EnvResourceField EnvSource = "ResourceField" // a container resource reference
)

// EnvVar is one resolved environment variable of a container.
type EnvVar struct {
	Name   string    `json:"name"`
	Source EnvSource `json:"source"`
	// Value is the literal value, the resolved ConfigMap value, or the
	// resolved pod field when core can resolve it. It is never set for Secrets.
	Value string `json:"value,omitempty"`
	// RefName and RefKey name the ConfigMap or Secret and its key. For a field
	// reference RefKey is the field path; for a resource field reference
	// RefName is the container and RefKey the resource, such as limits.cpu.
	RefName string `json:"refName,omitempty"`
	RefKey  string `json:"refKey,omitempty"`
	// Description is a readable summary of the source, such as "secretKeyRef db/password".
	Description string `json:"description,omitempty"`
	Optional    bool   `json:"optional,omitempty"`
	// EnvFrom is true for variables expanded from an envFrom source.
	EnvFrom bool `json:"envFrom,omitempty"`
	// Overridden is true when a later entry with the same name replaces this one in the container.
	Overridden bool `json:"overridden,omitempty"`
	// Link points at the referenced ConfigMap or Secret.
	Link *ObjectRef `json:"link,omitempty"`
	// Error is set when a reference could not be resolved, for example a missing key or a forbidden read.
	Error *Error `json:"error,omitempty"`
}

// EnvFromSource is one envFrom entry of a container.
type EnvFromSource struct {
	// Source is EnvConfigMap or EnvSecret.
	Source   EnvSource `json:"source"`
	Name     string    `json:"name"`
	Prefix   string    `json:"prefix,omitempty"`
	Optional bool      `json:"optional,omitempty"`
	// Keys is the number of variables the source contributed.
	Keys  int    `json:"keys"`
	Error *Error `json:"error,omitempty"`
	// Link points at the ConfigMap or Secret.
	Link *ObjectRef `json:"link,omitempty"`
}

// ContainerEnv is the environment of one container: envFrom variables first,
// then env entries, in the order the kubelet applies them.
type ContainerEnv struct {
	Container string `json:"container"`
	Init      bool   `json:"init,omitempty"`
	// Resolved is true when ConfigMap values were read and envFrom sources
	// expanded, as Core.PodEnv does. Without it, envFrom contributes no
	// variables and EnvFromSource.Keys is 0.
	Resolved bool            `json:"resolved,omitempty"`
	Vars     []EnvVar        `json:"vars"`
	EnvFrom  []EnvFromSource `json:"envFrom"`
}

// SecretEntry is one decoded key of a Secret.
type SecretEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	// Binary is true when the value is not valid UTF-8; Value then holds base64.
	Binary bool `json:"binary,omitempty"`
}

// SecretData is the decoded content of a Secret, sorted by key.
type SecretData struct {
	Ref     ObjectRef     `json:"ref"`
	Type    string        `json:"type"`
	Entries []SecretEntry `json:"entries"`
}

// DetailID identifies an open detail subscription.
type DetailID string

// ApplyResult is the outcome of a create or edit.
type ApplyResult struct {
	OK    bool   `json:"ok"`
	Error *Error `json:"error,omitempty"`
	// Current and Diff are set on conflict: the server's object and a diff against the user's edit.
	Current string  `json:"current,omitempty"`
	Diff    string  `json:"diff,omitempty"`
	Result  *Detail `json:"result,omitempty"`
}

// HighlightRule is one entry of the config highlight list.
type HighlightRule struct {
	Context    string   `json:"context" yaml:"context"`
	Namespaces []string `json:"namespaces,omitempty" yaml:"namespaces,omitempty"`
	Color      string   `json:"color" yaml:"color"`
	Protected  bool     `json:"protected" yaml:"protected"`
}

// EnvConfig controls the environment passed to exec plugins.
type EnvConfig struct {
	LoadLoginShell *bool  `json:"loadLoginShell,omitempty" yaml:"loadLoginShell,omitempty"`
	Path           string `json:"path,omitempty" yaml:"path,omitempty"`
}

// Config is the luns config file.
type Config struct {
	Kubeconfigs          []string            `json:"kubeconfigs,omitempty" yaml:"kubeconfigs,omitempty"`
	Env                  EnvConfig           `json:"env" yaml:"env,omitempty"`
	Highlight            []HighlightRule     `json:"highlight,omitempty" yaml:"highlight,omitempty"`
	AccessibleNamespaces map[string][]string `json:"accessibleNamespaces,omitempty" yaml:"accessibleNamespaces,omitempty"`
	// Aliases maps context names to short names, overriding the derived short names.
	Aliases map[string]string `json:"aliases,omitempty" yaml:"aliases,omitempty"`
	// FullContextNames shows full context names in tabs and the hotbar
	// instead of short names. Aliases are ignored while it is set.
	FullContextNames bool `json:"fullContextNames,omitempty" yaml:"fullContextNames,omitempty"`
}

// ConfigStatus is the current config plus any parse error.
type ConfigStatus struct {
	Config Config `json:"config"`
	Path   string `json:"path"`
	Error  *Error `json:"error,omitempty"`
}

// LogOptions selects a log stream. For a workload log, opened on a
// Deployment, StatefulSet, DaemonSet, ReplicaSet, or Job, every container of
// every followed pod is included: Container and AllContainers are ignored,
// and TailLines and SinceSeconds apply to each container.
type LogOptions struct {
	Container  string `json:"container"`
	Previous   bool   `json:"previous"`
	Timestamps bool   `json:"timestamps"`
	Follow     bool   `json:"follow"`
	// TailLines is the initial tail. 0 means the default of 1000.
	TailLines int `json:"tailLines,omitempty"`
	// SinceSeconds limits the log to lines newer than this many seconds
	// instead of a tail. The stream then holds the whole window, so its state
	// is Complete and LoadFullLog does nothing.
	SinceSeconds int `json:"sinceSeconds,omitempty"`
	// AllContainers merges the logs of every container of the pod, init
	// containers included while they run, into one stream ordered by
	// timestamp. Each line starts with "[<container>] ". Container is ignored.
	AllContainers bool `json:"allContainers,omitempty"`
	// Sources narrows a workload log to some pods and containers, as
	// SetLogSources does. DownloadLog applies it too. Pod logs ignore it.
	Sources *LogSourceFilter `json:"sources,omitempty"`
}

// LogSourceFilter narrows a workload log to some pods and containers. A line
// is kept when its pod is in Pods and its container is in Containers; an
// empty list keeps every pod or container. The filter applies to FilterLog
// and SearchLog; LogLines still returns every line, so line numbers do not
// change. It does not change which pods are followed.
type LogSourceFilter struct {
	Pods       []string `json:"pods,omitempty"`
	Containers []string `json:"containers,omitempty"`
}

// LogSource is the pod and container of lines in a workload log.
type LogSource struct {
	Pod string `json:"pod"`
	// Short is the generated suffix of the pod name, for example "7lqwf" for
	// "web-7cb9dd566c-7lqwf" or "2" for the StatefulSet pod "web-2", or the
	// full name when the name has no such suffix.
	Short     string `json:"short"`
	Container string `json:"container"`
}

// LogPodState is the state of a pod in a workload log.
type LogPodState string

const (
	LogPodFollowing LogPodState = "Following" // streaming, or waiting for a container; see LogPod.Waiting
	LogPodDone      LogPodState = "Done"      // every container finished, or the log does not follow; lines stay
	LogPodGone      LogPodState = "Gone"      // the pod was deleted; its lines stay
)

// LogPod is one pod of a workload log.
type LogPod struct {
	Name       string      `json:"name"`
	Short      string      `json:"short"`
	State      LogPodState `json:"state"`
	Containers []string    `json:"containers,omitempty"`
	// Waiting is set while a container of the pod waits, as "<container>: <reason>".
	Waiting string `json:"waiting,omitempty"`
	// Error is a failure of one of the pod's log requests, such as Forbidden.
	Error *Error `json:"error,omitempty"`
}

// LogID identifies an open log stream.
type LogID string

// LogState is the state of a log stream.
type LogState string

const (
	LogWaiting  LogState = "Waiting"  // the container has not started or is restarting; see WaitingReason
	LogTail     LogState = "Tail"     // only the initial tail is loaded
	LogFetching LogState = "Fetching" // the full log is being fetched
	LogComplete LogState = "Complete" // the full available log is loaded
	LogFailed   LogState = "Failed"
)

// LogStatus describes a log stream.
type LogStatus struct {
	ID LogID `json:"id"`
	// Seq orders statuses the same way as ViewStatus.Seq.
	Seq   uint64   `json:"seq"`
	State LogState `json:"state"`
	// Lines is the number of lines available to read.
	Lines int `json:"lines"`
	// Following is true while new lines are streaming in.
	Following bool `json:"following"`
	// WaitingReason is set in the Waiting state, for example "ContainerCreating"
	// or "PodInitializing". Lines already loaded stay readable while waiting.
	WaitingReason string `json:"waitingReason,omitempty"`
	Error         *Error `json:"error,omitempty"`
	// DiskWarning is set when free space in the cache directory is low.
	DiskWarning string `json:"diskWarning,omitempty"`
	// RotatedNote is set when the start of the available log is reached,
	// to state that older output may have been rotated on the node.
	RotatedNote string `json:"rotatedNote,omitempty"`
	// Epoch increments when the full log replaces the tail, and in a workload
	// log also when a batch of recent lines merges in (see History). Prepended
	// is the number of lines the full log or the batch added. OldFirstLine is the line number in
	// the full log of the line that was first before it; a frontend adds it
	// to its top line to keep the same lines on screen. In a single-container
	// log both are equal. In a merged log, lines of the full log can land
	// between old lines, so OldFirstLine is exact for the old first line only.
	Epoch        int `json:"epoch"`
	Prepended    int `json:"prepended"`
	OldFirstLine int `json:"oldFirstLine"`
	// Pods lists every pod of a workload log: the pods that are not gone
	// (Following or Done), running pods first, then the newest, then the gone
	// pods, most recently deleted first. Pod logs leave it empty. A log status
	// event leaves it out while the list is the same as in the previous event
	// of the same log, so a frontend keeps the last list it received;
	// LogStatus always fills it.
	Pods []LogPod `json:"pods,omitempty"`
	// Sources is the source filter of a workload log, if one is set.
	Sources *LogSourceFilter `json:"sources,omitempty"`
	// History is set while a workload log loads the recent lines of its
	// containers in the background. Each finished batch merges in as a
	// prepend: Epoch increments and OldFirstLine maps the old first line, as
	// after LoadFullLog. It is nil once every container's lines are loaded.
	History *LogHistory `json:"history,omitempty"`
}

// LogHistory is the progress of a workload log's background history load.
type LogHistory struct {
	// Loaded counts the containers whose recent lines are merged, of Total.
	Loaded int `json:"loaded"`
	Total  int `json:"total"`
	// TailLines is the number of recent lines requested per container.
	TailLines int `json:"tailLines"`
}

// LogLines is a range of log lines.
type LogLines struct {
	ID     LogID    `json:"id"`
	Offset int      `json:"offset"`
	Lines  []string `json:"lines"`
	Total  int      `json:"total"`
	Epoch  int      `json:"epoch"`
	// Workload logs only: Sources lists the pod and container of the lines in
	// this range, and SourceIndex holds the index into Sources of each line,
	// or -1 for a line without a source. Lines hold the message text only.
	Sources     []LogSource `json:"sources,omitempty"`
	SourceIndex []int       `json:"sourceIndex,omitempty"`
}

// LogSearchResult lists matching line numbers.
type LogSearchResult struct {
	ID      LogID `json:"id"`
	Matches []int `json:"matches"`
	// Truncated is true when the match list hit its limit.
	Truncated bool `json:"truncated"`
	Epoch     int  `json:"epoch"`
}

// LogFilterLines is a range of the lines that match a log filter.
type LogFilterLines struct {
	ID     LogID `json:"id"`
	Offset int   `json:"offset"`
	// Lines are the matching lines from Offset; Numbers holds their line numbers in the log.
	Lines   []string `json:"lines"`
	Numbers []int    `json:"numbers"`
	// Total is the number of matching lines in the log.
	Total int `json:"total"`
	Epoch int `json:"epoch"`
	// Sources and SourceIndex are set for workload logs, as in LogLines.
	Sources     []LogSource `json:"sources,omitempty"`
	SourceIndex []int       `json:"sourceIndex,omitempty"`
}

// DeletePropagation is the propagation policy of a delete.
type DeletePropagation string

const (
	PropagationBackground DeletePropagation = "Background"
	PropagationForeground DeletePropagation = "Foreground"
	PropagationOrphan     DeletePropagation = "Orphan"
)

// DeleteOptions modifies a delete.
type DeleteOptions struct {
	// Propagation defaults to Background.
	Propagation DeletePropagation `json:"propagation,omitempty"`
	// GracePeriodSeconds overrides the object's grace period when set.
	GracePeriodSeconds *int64 `json:"gracePeriodSeconds,omitempty"`
	// Force deletes with grace period 0, as kubectl delete --force --grace-period=0 does.
	Force bool `json:"force,omitempty"`
}

// DrainOptions follows kubectl drain. core.DefaultDrainOptions returns the
// options that match a drain without options.
type DrainOptions struct {
	// GracePeriodSeconds is passed to each eviction or delete; -1 uses each pod's own.
	GracePeriodSeconds int `json:"gracePeriodSeconds"`
	// TimeoutSeconds bounds the whole drain; 0 uses core's default of 10 minutes.
	TimeoutSeconds int `json:"timeoutSeconds"`
	// DeleteEmptyDirData allows evicting pods that use emptyDir volumes.
	DeleteEmptyDirData bool `json:"deleteEmptyDirData"`
	// Force allows evicting pods without a controller.
	Force bool `json:"force"`
	// DisableEviction deletes pods instead of evicting them, bypassing PodDisruptionBudgets.
	DisableEviction bool `json:"disableEviction"`
}

// ExecID identifies an exec session.
type ExecID string

// ExecStatus describes an exec session.
type ExecStatus struct {
	ID       ExecID `json:"id"`
	Running  bool   `json:"running"`
	ExitCode *int   `json:"exitCode,omitempty"`
	Error    *Error `json:"error,omitempty"`
}

// PortForwardID identifies a port-forward.
type PortForwardID string

// PortForwardState is the state of a port-forward.
type PortForwardState string

const (
	PFStarting     PortForwardState = "Starting"
	PFActive       PortForwardState = "Active"
	PFReconnecting PortForwardState = "Reconnecting"
	PFFailed       PortForwardState = "Failed"
	PFStopped      PortForwardState = "Stopped"
)

// PortForwardSpec defines a port-forward. Target is a pod or a service.
type PortForwardSpec struct {
	Target     ObjectRef `json:"target"`
	RemotePort int       `json:"remotePort"`
	// LocalPort 0 picks a free port.
	LocalPort int    `json:"localPort"`
	Address   string `json:"address,omitempty"`
}

// PortForwardStatus describes a port-forward.
type PortForwardStatus struct {
	ID        PortForwardID    `json:"id"`
	Spec      PortForwardSpec  `json:"spec"`
	State     PortForwardState `json:"state"`
	LocalPort int              `json:"localPort"`
	Pod       string           `json:"pod,omitempty"`
	Error     *Error           `json:"error,omitempty"`
}

// DrainProgress reports one pod during a drain.
type DrainProgress struct {
	Node      string `json:"node"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	State     string `json:"state"` // Pending, Evicting, Deleting, Blocked, Evicted, Skipped, Failed
	Message   string `json:"message,omitempty"`
}

// DrainID identifies a drain operation.
type DrainID string

// DrainStatus describes a drain operation.
type DrainStatus struct {
	ID    DrainID         `json:"id"`
	Node  string          `json:"node"`
	Done  bool            `json:"done"`
	Error *Error          `json:"error,omitempty"`
	Pods  []DrainProgress `json:"pods"`
}

// EventType names an event sent from core to frontends.
type EventType string

const (
	EvContexts    EventType = "contexts"
	EvContext     EventType = "context"
	EvResources   EventType = "resources"
	EvViewStatus  EventType = "viewStatus"
	EvViewChanged EventType = "viewChanged"
	EvDetail      EventType = "detail"
	EvConfig      EventType = "config"
	EvLogStatus   EventType = "logStatus"
	EvExecStatus  EventType = "execStatus"
	EvPortForward EventType = "portForward"
	EvDrain       EventType = "drain"
	EvNotice      EventType = "notice"
)

// ViewChanged reports a new version of a view.
type ViewChanged struct {
	ID      ViewID `json:"id"`
	Version uint64 `json:"version"`
	Total   int    `json:"total"`
}

// ResourcesChanged reports new discovery results for a context.
type ResourcesChanged struct {
	Context   string         `json:"context"`
	Resources []ResourceKind `json:"resources"`
	Stale     bool           `json:"stale"`
}

// DetailEvent reports an update to a detail subscription.
type DetailEvent struct {
	ID DetailID `json:"id"`
	// Seq orders events the same way as ViewStatus.Seq.
	Seq    uint64  `json:"seq"`
	Detail *Detail `json:"detail,omitempty"`
	Error  *Error  `json:"error,omitempty"`
}

// Notice is a message for the user, such as a shell environment failure.
type Notice struct {
	Level   string `json:"level"` // info, warn, error
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

// Event is one event from core. Exactly one payload field is set, matching Type.
type Event struct {
	Type        EventType          `json:"type"`
	Contexts    []ContextInfo      `json:"contexts,omitempty"`
	Context     *ContextInfo       `json:"context,omitempty"`
	Resources   *ResourcesChanged  `json:"resources,omitempty"`
	ViewStatus  *ViewStatus        `json:"viewStatus,omitempty"`
	ViewChanged *ViewChanged       `json:"viewChanged,omitempty"`
	Detail      *DetailEvent       `json:"detail,omitempty"`
	Config      *ConfigStatus      `json:"config,omitempty"`
	LogStatus   *LogStatus         `json:"logStatus,omitempty"`
	ExecStatus  *ExecStatus        `json:"execStatus,omitempty"`
	PortForward *PortForwardStatus `json:"portForward,omitempty"`
	Drain       *DrainStatus       `json:"drain,omitempty"`
	Notice      *Notice            `json:"notice,omitempty"`
}
