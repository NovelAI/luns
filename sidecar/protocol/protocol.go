// Package protocol defines the WebSocket protocol between the luns sidecar and
// the GUI. tygo generates TypeScript definitions from this package.
//
// Text frames carry JSON: a client sends Request, the sidecar answers with
// Response carrying the same ID, and pushes EventMessage at any time.
//
// Binary frames carry exec terminal data: one byte frame type, a 4-byte
// big-endian channel number from StartExecResult, then the payload.
package protocol

import (
	"encoding/json"

	"github.com/NovelAI/luns/core/api"
)

// Request is a client call.
type Request struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty" tstype:"unknown"`
}

// Response answers a Request. Exactly one of Result and Error is set.
type Response struct {
	ID     int64      `json:"id"`
	Result any        `json:"result,omitempty" tstype:"unknown"`
	Error  *api.Error `json:"error,omitempty"`
}

// EventMessage carries a core event.
type EventMessage struct {
	Event api.Event `json:"event"`
}

// Binary frame types.
const (
	FrameExecOutput byte = 1 // sidecar to client
	FrameExecInput  byte = 2 // client to sidecar
)

// Method names. Params and results are the types named in each comment.
const (
	MHello              = "hello"              // none -> HelloResult
	MContexts           = "contexts"           // none -> []api.ContextInfo
	MConnect            = "connect"            // ContextParams -> null
	MConnectAll         = "connectAll"         // none -> null
	MDisconnect         = "disconnect"         // ContextParams -> null
	MRetryNow           = "retryNow"           // ContextParams -> null
	MCancelAuth         = "cancelAuth"         // ContextParams -> null
	MResources          = "resources"          // ContextParams -> []api.ResourceKind
	MOpenView           = "openView"           // OpenViewParams -> api.ViewID
	MUpdateView         = "updateView"         // UpdateViewParams -> null
	MCloseView          = "closeView"          // ViewIDParams -> null
	MViewStatus         = "viewStatus"         // ViewIDParams -> api.ViewStatus
	MWindow             = "window"             // WindowParams -> api.Window
	MGet                = "get"                // RefParams -> api.Detail
	MOpenDetail         = "openDetail"         // RefParams -> api.DetailID
	MCloseDetail        = "closeDetail"        // DetailIDParams -> null
	MCreate             = "create"             // CreateParams -> api.ApplyResult
	MEdit               = "edit"               // EditParams -> api.ApplyResult
	MDelete             = "delete"             // ConfirmRefParams -> null
	MScale              = "scale"              // ScaleParams -> null
	MRestart            = "restart"            // RefParams -> null
	MEvict              = "evict"              // ConfirmRefParams -> null
	MCordon             = "cordon"             // CordonParams -> null
	MDrain              = "drain"              // DrainParams -> api.DrainID
	MCancelDrain        = "cancelDrain"        // DrainIDParams -> null
	MConfig             = "config"             // none -> api.ConfigStatus
	MSetConfig          = "setConfig"          // SetConfigParams -> null
	MOpenLog            = "openLog"            // OpenLogParams -> api.LogID; a workload ref opens a workload log
	MLogLines           = "logLines"           // LogLinesParams -> api.LogLines
	MLoadFullLog        = "loadFullLog"        // LogIDParams -> null
	MSearchLog          = "searchLog"          // SearchLogParams -> api.LogSearchResult
	MDownloadLog        = "downloadLog"        // DownloadLogParams -> null
	MCloseLog           = "closeLog"           // LogIDParams -> null
	MStartExec          = "startExec"          // StartExecParams -> StartExecResult
	MResizeExec         = "resizeExec"         // ResizeExecParams -> null
	MCloseExec          = "closeExec"          // ExecIDParams -> null
	MStartPortForward   = "startPortForward"   // StartPortForwardParams -> api.PortForwardID
	MStopPortForward    = "stopPortForward"    // PortForwardIDParams -> null
	MPortForwards       = "portForwards"       // none -> []api.PortForwardStatus
	MSchema             = "schema"             // SchemaParams -> JSON schema object
	MDiagnostics        = "diagnostics"        // none -> string
	MPodMetrics         = "podMetrics"         // RefParams -> api.PodMetrics
	MPodEnv             = "podEnv"             // PodEnvParams -> api.ContainerEnv
	MSecretValue        = "secretValue"        // SecretValueParams -> string
	MSecretData         = "secretData"         // RefParams -> api.SecretData
	MFilterLog          = "filterLog"          // FilterLogParams -> api.LogFilterLines
	MDeleteWithOptions  = "deleteWithOptions"  // DeleteWithOptionsParams -> null
	MStartAttach        = "startAttach"        // StartAttachParams -> StartExecResult; data uses the exec frames
	MRollbackReplicaSet = "rollbackReplicaSet" // ConfirmRefParams -> api.ObjectRef (the Deployment)
	MUsedBy             = "usedBy"             // RefParams -> api.UsedByResult
	MSetLogSources      = "setLogSources"      // SetLogSourcesParams -> null
	MRunOverviewAction  = "runOverviewAction"  // RunOverviewActionParams -> api.ActionResult
	MOwnerChain         = "ownerChain"         // RefParams -> []api.OwnerRef
)

type HelloResult struct {
	Version       string                  `json:"version"`
	Contexts      []api.ContextInfo       `json:"contexts"`
	Config        api.ConfigStatus        `json:"config"`
	PortForwards  []api.PortForwardStatus `json:"portForwards"`
	ShellEnvError string                  `json:"shellEnvError,omitempty"`
}

type ContextParams struct {
	Context string `json:"context"`
}

type OpenViewParams struct {
	Spec api.ViewSpec `json:"spec"`
}

type UpdateViewParams struct {
	ID   api.ViewID   `json:"id"`
	Spec api.ViewSpec `json:"spec"`
}

type ViewIDParams struct {
	ID api.ViewID `json:"id"`
}

type WindowParams struct {
	ID     api.ViewID `json:"id"`
	Offset int        `json:"offset"`
	Limit  int        `json:"limit"`
}

type RefParams struct {
	Ref api.ObjectRef `json:"ref"`
}

type DetailIDParams struct {
	ID api.DetailID `json:"id"`
}

type CreateParams struct {
	Context  string `json:"context"`
	Manifest string `json:"manifest"`
}

type EditParams struct {
	Ref      api.ObjectRef `json:"ref"`
	Manifest string        `json:"manifest"`
	Confirm  string        `json:"confirm"`
}

type ConfirmRefParams struct {
	Ref     api.ObjectRef `json:"ref"`
	Confirm string        `json:"confirm"`
}

type ScaleParams struct {
	Ref      api.ObjectRef `json:"ref"`
	Replicas int           `json:"replicas"`
	Confirm  string        `json:"confirm"`
}

type CordonParams struct {
	Context string `json:"context"`
	Node    string `json:"node"`
	Cordon  bool   `json:"cordon"`
}

type DrainParams struct {
	Context string `json:"context"`
	Node    string `json:"node"`
	Confirm string `json:"confirm"`
	// Options selects kubectl drain options; nil drains as before.
	Options *api.DrainOptions `json:"options,omitempty"`
}

type DrainIDParams struct {
	ID api.DrainID `json:"id"`
}

type SetConfigParams struct {
	Config api.Config `json:"config"`
}

type OpenLogParams struct {
	Ref     api.ObjectRef  `json:"ref"`
	Options api.LogOptions `json:"options"`
}

type LogIDParams struct {
	ID api.LogID `json:"id"`
}

type LogLinesParams struct {
	ID     api.LogID `json:"id"`
	Offset int       `json:"offset"`
	Limit  int       `json:"limit"`
}

type SearchLogParams struct {
	ID     api.LogID      `json:"id"`
	Search api.SearchSpec `json:"search"`
}

type DownloadLogParams struct {
	Ref     api.ObjectRef  `json:"ref"`
	Options api.LogOptions `json:"options"`
	Path    string         `json:"path"`
}

type StartExecParams struct {
	Ref       api.ObjectRef `json:"ref"`
	Container string        `json:"container"`
	Command   []string      `json:"command,omitempty"`
	Cols      uint16        `json:"cols"`
	Rows      uint16        `json:"rows"`
}

type StartExecResult struct {
	ID      api.ExecID `json:"id"`
	Channel uint32     `json:"channel"`
}

type ExecIDParams struct {
	ID api.ExecID `json:"id"`
}

type ResizeExecParams struct {
	ID   api.ExecID `json:"id"`
	Cols uint16     `json:"cols"`
	Rows uint16     `json:"rows"`
}

type StartPortForwardParams struct {
	Spec api.PortForwardSpec `json:"spec"`
}

type PortForwardIDParams struct {
	ID api.PortForwardID `json:"id"`
}

type SchemaParams struct {
	Context string  `json:"context"`
	GVR     api.GVR `json:"gvr"`
}

type PodEnvParams struct {
	Ref       api.ObjectRef `json:"ref"`
	Container string        `json:"container"`
}

type SecretValueParams struct {
	Ref api.ObjectRef `json:"ref"`
	Key string        `json:"key"`
}

// SetLogSourcesParams sets the source filter of a workload log; an empty filter removes it.
type SetLogSourcesParams struct {
	ID      api.LogID           `json:"id"`
	Sources api.LogSourceFilter `json:"sources"`
}

type FilterLogParams struct {
	ID     api.LogID      `json:"id"`
	Search api.SearchSpec `json:"search"`
	Offset int            `json:"offset"`
	Limit  int            `json:"limit"`
}

type DeleteWithOptionsParams struct {
	Ref     api.ObjectRef     `json:"ref"`
	Options api.DeleteOptions `json:"options"`
	Confirm string            `json:"confirm"`
}

type StartAttachParams struct {
	Ref       api.ObjectRef `json:"ref"`
	Container string        `json:"container"`
	Cols      uint16        `json:"cols"`
	Rows      uint16        `json:"rows"`
}

// RunOverviewActionParams runs the overview action with this ID; Confirm is
// the protected-namespace confirmation when core asks for one.
type RunOverviewActionParams struct {
	Ref     api.ObjectRef `json:"ref"`
	Action  string        `json:"action"`
	Confirm string        `json:"confirm"`
}
