# luns architecture

luns is a desktop Kubernetes client with two frontends over one Go library. The library, `core`, owns every connection to the Kubernetes API and all state derived from it. The terminal UI and the Electron GUI render what `core` reports. [README.md](../README.md) covers building, running, and releasing.

## Repository layout

| Path | Contents |
|---|---|
| `core/` | The library: kubeconfig and config loading, cluster connections, discovery, sources, views, details, overviews, actions, logs, exec, port-forward, pod metrics, request accounting. |
| `core/api/` | The data types exchanged between `core` and frontends. The sidecar sends them as JSON, and the GUI's TypeScript types are generated from them. |
| `core/shellenv/` | Reads the login shell environment for exec plugins. |
| `tui/`, `cmd/luns/` | The terminal UI on Bubble Tea v2. `cmd/luns` parses flags and calls `tui.Run` (`tui/run.go`). |
| `sidecar/`, `cmd/luns-sidecar/` | The GUI backend: a WebSocket server over `core`. |
| `sidecar/protocol/` | The wire protocol between the sidecar and the GUI. |
| `gui/electron/` | The Electron main process and preload script. |
| `gui/src/` | The React renderer. `gui/src/api/` holds the generated types; `gui/src/lib/` holds the RPC client, store, and view hooks; `gui/src/components/` holds the UI. |
| `cmd/luns-debug/` | A headless CLI over `core` for diagnosing connections and measuring requests. |
| `internal/testenv/` | Test helpers: envtest API server, fault-injecting proxy, fake exec plugin, log proxy. |

## Layering

`core` is a Go library with no knowledge of any frontend (`core/core.go`). Frontends call methods on `*core.Core` and receive `api.Event` values from `Core.Subscribe`. `core` builds table rows, sorts and filters them, runs searches, builds detail overviews, enforces the protected-namespace rule, and classifies every error. A frontend requests a view by spec and reads rows by range; it does not hold Kubernetes objects or compute columns.

The split exists for two reasons. Both frontends show the same columns, sort orders, overview sections, and state transitions, because one implementation produces them. Correctness work, such as list consistency, watch resumption, error classification, and the protected-target check, happens in one place and is tested once against a real API server.

Each frontend process owns its own `Core`. No shared daemon exists, so there is no long-lived background process whose own failures could affect the UI.

## Process model

```
 +---------------------------- Electron app ----------------------------+
 |                                                                      |
 |  renderer (gui/src)            preload (gui/electron/preload.ts)     |
 |  React, sandboxed   <-- IPC -->  window.luns bridge                  |
 |        |                              |                              |
 |        | WebSocket ws://127.0.0.1:<port>/ws                          |
 |        | (X-Luns-Token added by main)  |  IPC                        |
 |        |                              v                              |
 |        |                     main (gui/electron/main.ts)             |
 |        |                     spawns and supervises the sidecar       |
 +--------|------------------------------|------------------------------+
          |                              | stdin/stdout pipes, env LUNS_TOKEN
          v                              v
 +-------------------------------------------------+
 | luns-sidecar (cmd/luns-sidecar, sidecar/)        |      luns (TUI)        luns-debug
 |   core (in-process)                              |      core (in-process) core (in-process)
 +-------------------------------------------------+
          |                                                  |                  |
          +------------- HTTPS to each API server -----------+------------------+
```

### TUI and luns-debug

`cmd/luns` and `cmd/luns-debug` link `core` directly and run in one process. `tui.Run` creates a `Core`, subscribes to its events, and forwards each one into the Bubble Tea program as a message (`tui/run.go`). Neither loads the login shell environment by default, because a terminal process already inherits it; `luns-debug -shell-env` loads it to reproduce the GUI's behaviour.

### Electron main and the sidecar

The Electron main process (`gui/electron/main.ts`) generates a 32-byte random token per launch and spawns `luns-sidecar` (`gui/electron/sidecar.ts`) with three environment variables: `LUNS_TOKEN`, `LUNS_ORIGINS` (the allowed `Origin` values: `file://`, plus the Vite dev server origin in development), and `LUNS_LOG_FILE`. The sidecar listens on `127.0.0.1` port 0 and prints `LUNS_LISTENING <port>` on stdout (`cmd/luns-sidecar/main.go`). Main reads that line, then installs a `session.webRequest.onBeforeSendHeaders` hook that adds `X-Luns-Token` to every request to that port, the WebSocket upgrade included. The renderer receives the port and never the token.

The sidecar (`sidecar/server.go`) rejects `/ws` and `/healthz` requests whose token does not match, using a constant-time compare, and rejects a request whose `Origin` header is present and not in the allowed list. The sidecar exits when its stdin reaches EOF, which is the orphan guard on macOS, where no parent-death signal exists. Main restarts an exited sidecar with exponential backoff from 1 to 30 seconds, kills a sidecar that reports no port within 30 seconds, and on quit closes stdin, sends SIGTERM, and sends SIGKILL after 2 seconds.

### Protocol

One WebSocket connection serves one window. Text frames carry JSON (`sidecar/protocol/protocol.go`):

- A request is `{id, method, params}`. The method names and their parameter and result types are listed as constants in `protocol.go`, for example `openView`, `window`, `openDetail`, `openLog`, `logLines`, `startExec`.
- A response is `{id, result}` or `{id, error}`, where `error` is an `api.Error` with a kind, a message, and a detail.
- An event is `{event}` and carries one `api.Event` (`core/api/api.go`). Events are pushed at any time: context state, discovery results, view status and changes, detail updates, log status, exec status, port-forward status, drain progress, config changes, and notices.

Binary frames carry exec and attach terminal data only: one frame type byte (`FrameExecOutput` = 1, `FrameExecInput` = 2), a 4-byte big-endian channel number returned by `startExec` or `startAttach`, and the payload. Logs are read by line range over JSON requests, and port-forwards listen on local TCP ports that the sidecar's `core` opens directly.

The sidecar handles each request in its own goroutine and filters per-connection events (view, detail, log, and exec events) to the resources that connection opened. Views, details, logs, and exec sessions belong to the connection and close with it; port-forwards are global to the sidecar and survive a window reload. The renderer's client (`gui/src/lib/rpc.ts`) reconnects with backoff and increments a generation counter on each successful open, which hooks such as `useView` use to reopen their views.

### Preload bridge

The renderer runs with `contextIsolation`, `sandbox`, and no Node integration. The preload script (`gui/electron/preload.ts`) exposes `window.luns` with: `init` (sidecar port, safe-mode flag, saved state, zoom, versions, log directory), `onSidecar` (sidecar phase changes: starting, running with a port, exited), `onMenu`, `onZoom`, `setZoom`, `saveState`, `healthy`, `saveDialog`, `openExternal` (restricted by main to `http(s)://127.0.0.1` and `localhost` URLs, for port-forwards), `copyDiagnostics`, `copyText`, and `log`. The types are in `gui/src/lib/bridge.ts`.

### Generated TypeScript types

`make gen` runs `tygo generate` with `tygo.yaml`. It writes `gui/src/api/types.ts` from `core/api` and `gui/src/api/protocol.ts` from `sidecar/protocol`. Both files are generated and must not be edited by hand; a change to a Go type in either package needs `make gen` in the same commit.

## Cluster connections

### Kubeconfig loading

`core` reads the kubeconfig files in `$KUBECONFIG`, else `~/.kube/config`, plus the paths in the config's `kubeconfigs` key and any paths passed in `Options.Kubeconfigs` (`core/kubeconfig.go`). It never copies or writes them. An fsnotify watcher on each file's directory reloads them 100 ms after a change and publishes a `contexts` event when the set of contexts changed. A load error is published as a notice and the last good kubeconfig stays in use.

### One cluster per context

A `cluster` (`core/cluster.go`) is the connection to one kubeconfig context. It is created when a frontend connects the context or opens a view on it, and lives until `Disconnect` or `Close`. `cluster.setup` builds a `rest.Config`, creates one `http.Client` with `rest.HTTPClientFor`, wraps its transport with the request recorder, and builds the dynamic client and the typed clientset on that same client. Lists, watches, details, log streams, discovery, and the permission review therefore share one HTTP/2 connection per API server; Go's transport opens a second connection only when the server's concurrent stream limit is reached. Setup obtains exec plugin credentials first, then probes `/version` with a 15 second timeout.

### Encodings

Curated sources (see Views) and the pod list and watch of a workload log request `application/vnd.kubernetes.protobuf, application/json` and decode by the response's content type (`core/protobuf.go`). Lists in either encoding are decoded item by item from the response stream, so a page is never held whole. Table sources request `application/json;as=Table;v=v1;g=meta.k8s.io, application/json`, because Table responses and custom resources have no protobuf form. Details use JSON, because protobuf drops fields that the client library does not know, and an edit of such a YAML would write the object back without them. `Options.DisableProtobuf` (`luns-debug -json`) switches curated sources to JSON for comparison.

### Exec plugins and the login shell environment

client-go's exec plugin runner has no timeout, discards plugin stderr, and blocks every request to the cluster while a plugin waits on a browser login. `core` removes the exec config from the `rest.Config` and runs the plugin itself (`core/auth.go`):

- One plugin run per cluster at a time; concurrent requests wait for the same run.
- The token is cached in memory until 10 seconds before the `expirationTimestamp` the plugin returned, and dropped when the server answers 401.
- A run longer than `Options.AuthWaitDelay` (1.5 seconds) puts the cluster in `AuthWaiting` with a message such as "Waiting for browser login". `CancelAuth` kills the plugin's process group.
- The timeout is 180 seconds for interactive plugins (`oidc-login`, `kubelogin`, or `interactiveMode: Always`) and 30 seconds otherwise.
- Plugin stderr, up to 64 KiB, goes into the `Detail` of the resulting `Auth` error, so frontends show it.
- TODO: SUPPORT CLIENT CERTIFICATE CREDENTIALS FROM EXEC PLUGINS. A plugin that returns a certificate instead of a token fails with an explanatory error.

The plugin's `PATH` comes from `Options.Env` with the config's `env.path` prepended (`Core.pluginEnv`). A process started from Finder or the Dock does not inherit the login shell's `PATH`, so the sidecar calls `shellenv.Load` at startup unless `env.loadLoginShell` is false (`core/shellenv/shellenv.go`). It runs `$SHELL -l -i -c` with a script that prints a random marker, `/usr/bin/env -0`, and the marker again, parses the NUL-separated output between the markers, sets `TERM=dumb` and variables that disable common shell integrations, runs the shell in its own process group, and kills it after 10 seconds. A failure does not block startup: the sidecar reports it in the `hello` result and the GUI shows a banner.

### Cluster states and error classification

`ContextInfo.State` is one of `Idle`, `Connecting`, `AuthWaiting`, `Ready`, `Degraded`, or `Failed` (`core/api/api.go`). `cluster.stateLocked` combines the connection loop's base state with the health of the cluster's sources: an exec plugin run in progress shows as `AuthWaiting`, a source failing with `Auth` turns a `Ready` cluster `Failed`, and a source failing with `Unreachable` or `Server` turns it `Degraded`. A `Failed` cluster carries the error and the time of the next automatic retry; `RetryNow` skips the wait. Backoff starts at `Options.RetryBase` (1 second), doubles per attempt up to `Options.RetryMax` (60 seconds), and adds up to 20% jitter.

`classify` (`core/errors.go`) maps every error to an `api.Error`. HTTP status codes map as 401 to `Auth`, 403 to `Forbidden`, 404 to `NotFound`, 409 to `Conflict`, 400 and 422 to `Invalid`, and anything else to `Server`. Exec plugin failures are `Auth`. Timeouts and network errors are `Unreachable`. `Protected` comes from the protected-target check, and anything unrecognised is `Internal`. The message keeps the server's own text.

### Discovery

`cluster.loadDiscovery` (`core/cluster.go`) serves a cached result first, when one exists in `<cache dir>/luns/discovery/`, keyed by a hash of the context name and server URL. It then lists CustomResourceDefinitions and APIServices once each, fetches discovery with `ServerPreferredResources` (client-go negotiates aggregated discovery, `apidiscovery.k8s.io/v2`, when the server supports it), and starts one watcher per kind from those lists' resourceVersions. A CRD or APIService created between a discovery fetch and the watchers' first list would produce no watch event, so discovery is fetched after the lists: once when a cached result is on screen, and twice (before and after) when there is none, because views wait for discovery. The watchers refresh discovery on every CRD or APIService change, which covers new custom resources and aggregated APIs such as metrics-server. A source that gets 404 also triggers a refresh. Each fresh result is written back to the cache through a temporary file and a rename.

After discovery, `refreshRBAC` runs one `SelfSubjectRulesReview` in the context's default namespace and marks kinds the user cannot list as `Listable: false`, which the GUI uses to dim sidebar entries. An incomplete review marks every kind listable.

## Views

### ViewSpec

A view is the row set behind one table. `api.ViewSpec` names the context and GVR and filters with `Namespaces` (empty means all), `LabelSelector`, `FieldSelector`, `OwnerUID` (rows whose owner references include the UID), `Faults` (rows with a cell or container state in the warn or error class), `Search` (query, case sensitivity, regex, inverse), and `Sort`. `OpenView` returns an ID; `UpdateView` changes everything except the context and GVR; `Window(id, offset, limit)` returns a range of rows with the view's version and total; `CloseView` releases it (`core/view.go`).

### Sources: list and watch

A source (`core/source.go`) lists and watches one collection, keyed by GVR, namespace, label selector, and field selector. Sources are reference counted per cluster, shared by every view with the same key, and stop `Options.GracePeriod` (5 minutes) after the last view releases them, so a reopened view finds its rows still current. The loop does not use client-go informers, so that `core` controls progress reporting, error classification, and staleness directly:

- A list issues paginated requests with `limit=Options.PageSize` (5000) and an empty resourceVersion, which gives consistent reads that support pagination. The total for the progress bar is the first page's item count plus `metadata.remainingItemCount`; with a selector the server omits the count and progress has no total. An expired continue token restarts the list.
- The row set is replaced only when the full list completes. A failed or interrupted load never clears existing rows.
- The watch starts from the list's resourceVersion with `allowWatchBookmarks=true` and a randomised `timeoutSeconds` between 300 and 600. Bookmarks and events advance the resume point, so a watch that ends normally resumes from where it stopped without a relist. 410 Gone triggers a relist that keeps the current rows until it completes.
- Kinds whose verbs lack `watch` are relisted every 15 seconds.
- A failure before the first list completes makes the source `Failed`. After it, `Unreachable` and `Server` errors make it `Stale` with the time the outage began, and other errors make it `Failed`. Retries use the cluster backoff.

When a cluster-wide list of a namespaced kind is forbidden, the view switches to per-namespace sources: the namespaces in the config's `accessibleNamespaces` for the context, plus the kubeconfig context's own namespace when it sets one, intersected with the view's namespace filter. Without any such namespace the view stays `Failed` with kind `Forbidden`. A scoped view, meaning one with a namespace filter and an owner or selector filter, such as an overview's related list, uses per-namespace sources from the start unless a synced cluster-wide source with the same selectors already exists (`scopedSpec` in `core/view.go`).

### Row building

Twelve curated kinds have hand-written columns in `core/rows.go`: Pod, Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob, Node, Service, Namespace, Event, and PersistentVolumeClaim. A curated source decodes each object into its typed struct, builds a row, and discards the object, so only compact rows stay in memory. Every other kind, built-in or custom, uses a Table source: the server returns column definitions, including a CRD's `additionalPrinterColumns`, and cell values, with `includeObject=Metadata` for the UID, creation time, and owner references. Watch events after the first omit the column definitions, so the source rebuilds minimal definitions from its columns. `core` appends an Age column when the server's columns have none.

A row is a key, an object ref, a list of typed cells, the owner UIDs (not sent over the wire), and highlight info applied at read time from the config. Cell kinds are `Text`, `Number`, `Age`, `Status` (with a status class used for colour), `Link` (with a target ref), `Containers` (one state per container), and `Quantity` (formatted text plus a numeric value in base units for sorting). Columns marked `Wide` are shown by default; the GUI's column menu and the TUI's `w` key hide them. Search skips them.

### View state and the rowsReady rule

`ViewStatus.State` is `Connecting`, `AuthWaiting`, `Loading` (with `Progress.Loaded` and `Progress.Total`, 0 when unknown), `Synced`, `Stale` (with `StaleSince`), or `Failed` (with an error). A view returns no rows until every one of its sources has completed a full list, so an empty table in `Synced` means the list is empty.

The view also keeps `rowsReady`, which is true only once its rows were rebuilt from sources that were all synced. Until then `view.status` reports `Loading` even when the sources are synced, so a frontend never sees `Synced` paired with rows that are not built yet. `rebuild` publishes the status before the `viewChanged` event, so a frontend sees `Synced` before it reads the first rows. `gui/src/lib/useRows.ts` reads a window only in `Synced` or `Stale`.

### Change events and reading by range

The view's goroutine rebuilds rows when a source changes, at most once per `Options.ViewCoalesce` (100 ms), and publishes `viewChanged` with the new version and total only when the row set changed. A one-second ticker republishes status so that retry times and `AuthWaiting` stay current; identical statuses are not resent. On `viewChanged`, a frontend re-reads only its visible range (`gui/src/lib/useView.ts`), so the GUI and TUI hold no more rows than they display.

### Seq ordering

`core` numbers every view status, log status, and detail event with a process-wide increasing `Seq`, taken at the moment the status is computed (`Core.nextSeq`). Statuses can reach a frontend out of order: the sidecar resends the current status when a view, detail, or log opens, from outside the ordered event stream, because events published before the connection registered the new ID were filtered out. A frontend therefore drops any status whose `Seq` is not above the last one it applied for that resource. The GUI does this with `seqGate` and keeps the newest status that arrived before the open call returned with `keepNewest` (`gui/src/lib/seq.ts`); the TUI compares `Seq` directly (`tui/model.go`, `tui/logs.go`).

### Sorting and search

Search runs in `core` over the visible, non-Wide columns: case-insensitive substring by default, with options for case sensitivity, regular expressions, and inverse matching. A view with an empty sort column uses the kind's default: Events by Last Seen, every other kind by Age, newest first, with ties broken by name in natural order and then by namespace (`effectiveSort` in `core/view.go`). Age columns sort newest first when `Desc` is false. `ViewStatus.Sort` reports the sort in effect, with `Default` set when the kind's default applies, and frontends draw the sort marker from it.

## Details and overviews

### Detail watch

`OpenDetail(ref)` follows one object with a single watch on its name (`core/detail.go`). The watch starts without a resourceVersion, so its first event carries the current object and no GET precedes it. Bookmarks keep the resume point recent, a watch that ends resumes from the last version, and 410 Gone starts over without a resourceVersion. When no object arrives within 1.5 seconds, `core` reads it once, which reports a missing object as deleted. A user who may get but not watch the object gets periodic reads with backoff. Each `detail` event carries an `api.Detail`: the YAML without managed fields, the resourceVersion, kind, UID, container names for pods, owner references, the workload selector, a deleted flag, and the overview.

Reads that can share a result go through `cluster.readObject`: `Get`, `OwnerChain`, `PodEnv` with its ConfigMap and Secret reads, Secret values, and a log's container check use the copy an open detail of the same object holds, and concurrent reads of one object make one request. Edits and the conflict diff read the server directly.

### Overview sections

`buildOverview` (`core/overview.go`) computes `Detail.Overview` from the object and the cluster's discovery data on every detail event, without API calls. It emits the owner references first, then the per-kind sections from `overviewKinds`, then generic sections every kind gets: a conditions table from `status.conditions` coloured by the condition's polarity, labels, annotations (collapsed), and finalizers. Custom resources get the generic sections without extra code. Per-kind builders exist for Pods, Deployments, CronJobs, Jobs (`core/overview_workloads.go`), and for ConfigMaps, Secrets, Services, Endpoints, EndpointSlices, Ingresses, NetworkPolicies, PersistentVolumeClaims, PersistentVolumes, StorageClasses, Namespaces, Nodes, StatefulSets, DaemonSets, ReplicaSets, HorizontalPodAutoscalers, PodDisruptionBudgets, ResourceQuotas, LimitRanges, ServiceAccounts, Roles, ClusterRoles, RoleBindings, ClusterRoleBindings, and both Event APIs.

A section has a title and one payload selected by `kind`. Each payload that needs data beyond the object names the call the frontend makes for it:

| Kind | Payload |
|---|---|
| `fields` | Label and value rows, each with an optional status class, link, and timestamp. |
| `table` | Columns and rows of cells with the same options. |
| `labels` | Key and value chips, for labels, selectors, and finalizers. |
| `text` | Named text blocks with a copy action, such as ConfigMap values. |
| `related` | A `ViewSpec` and column list that the frontend opens as a live view, such as a Deployment's ReplicaSets or a Node's pods. |
| `usedBy` | A ref to pass to `Core.UsedBy`, which scans the namespace's pods and pod-template workloads for references to a ConfigMap, Secret, PVC, or ServiceAccount (`core/usedby.go`). |
| `owners` | The owner references, which the frontend replaces with `Core.OwnerChain`, following controlling owners to the top. |
| `env` | Each container's environment as the pod spec states it, which the frontend replaces with `Core.PodEnv`; Secret values are read only when revealed, through `Core.SecretValue`. |
| `secret` | A Secret's keys and sizes without values; `Core.SecretData` reads the values on reveal or copy. |
| `usage` | Per-container requests and limits; `Core.PodMetrics` loads current usage. |
| `actions` | Buttons that `Core.RunOverviewAction` runs by ID. |

Actions are defined in `core`, so neither frontend has per-kind action code. CronJobs have Trigger now, which creates a Job from the template as `kubectl create job --from=cronjob/<name>` does, and Suspend or Resume, whichever applies to the current state (`core/cronjob.go`). `OverviewAction.Key` names the TUI key for the action. Suspend stops work, so in a protected namespace it needs the confirmation, like scaling to 0; trigger and resume do not. An unknown action ID fails with `Invalid`.

### Mutating actions

Create and edit run a server-side dry run first, then create, or PUT with the original resourceVersion; a 409 returns the server's current object and a diff against the user's edit (`core/actions.go`). Delete, scale, restart (the `kubectl.kubernetes.io/restartedAt` annotation), evict, cordon, drain, and ReplicaSet rollback are also in `core/actions.go`. Delete, evict, drain, scale to 0, applying an edit, and rollback call `checkProtected`, which returns a `Protected` error naming the text the user must type unless the caller passes it. Because `core` enforces the check, neither frontend can bypass it.

## Logs

### Spill file and index

A log stream (`core/logs.go`) writes its lines to a spill file in `<cache dir>/luns/logs/`. The file is unlinked as soon as it is created, so it disappears when the stream closes or the process exits. `core` keeps a sparse index in memory with the byte offset of every 1024th line; reading a range seeks to the nearest entry and scans forward. Memory therefore stays bounded however long the log is, and `core` imposes no line limit. Frontends read by range with `LogLines` (at most 5000 lines per call). A status flag warns when free space in the cache directory drops below `Options.DiskWarnBytes` (1 GiB).

Lines are always requested with timestamps. The timestamp orders lines when logs are merged, lets a followed stream resume with `sinceTime` without duplicates, and is stripped at read time unless the user asked for it.

### Pod logs: tail, then full load

`OpenLog` on a pod fetches the last `TailLines` lines (default 1000) with `follow` set, so the log displays at once; `SinceSeconds` fetches a time window instead. While a container waits to start or restarts, the stream reports `Waiting` with the reason and retries every 1 to 5 seconds, keeping loaded lines readable. When the user scrolls above the first line, the frontend calls `LoadFullLog`: `core` fetches the full log without `tailLines` into a new spill file, appends the followed lines newer than the fetch, and swaps the files. The status then reports an incremented `Epoch`, the number of lines `Prepended`, and `OldFirstLine`, the new line number of the line that was first before the load. A frontend adds `OldFirstLine` to its top line to keep the same lines on screen (`gui/src/components/LogTab.tsx`). Log states are `Waiting`, `Tail`, `Fetching`, `Complete`, and `Failed`; `RotatedNote` states that the API serves only the node's current log file.

With `AllContainers`, one stream reads every container of the pod, merges the initial lines by timestamp, and stores each line as `[<container>] <text>`.

### Workload logs

`OpenLog` on a Deployment, StatefulSet, DaemonSet, ReplicaSet, or Job opens a workload log (`core/workloadlog.go`), which merges the logs of every container of every pod the workload selects. Pods match the workload's label selector in its namespace; for StatefulSets, DaemonSets, and ReplicaSets they must also be controlled by the workload. `core` lists and watches the pods itself, in protobuf, because it needs each pod's containers, phase, and UID. Pods that join during a rollout are followed as they appear, and deleted pods keep their lines and show as gone. Each spill line stores `<ts> <source index> <text>`; `LogLines` returns the message text with `Sources` and `SourceIndex`, so frontends draw and colour the pod and container prefix themselves.

The open order keeps the first live line fast. The pod list goes out in a status as soon as the pods are listed. Every container's followed stream starts at once with `sinceTime` at the open time, so new lines appear within about a second. History loads in the background: each container requests `min(TailLines, max(20, 5000 / containers))` recent lines, 16 requests at a time, and finished requests merge in batches collected over 500 ms. Each batch merges by timestamp as a prepend with a new `Epoch` and an `OldFirstLine` mapping, and `LogStatus.History` reports progress. `LoadFullLog` cancels the history load and fetches every container's full log, 8 at a time.

`SetLogSources` narrows `FilterLog` and `SearchLog` to chosen pods and containers without changing which pods are followed or the line numbers `LogLines` returns. Log status events leave out the pod list while it is unchanged since the previous event, and frontends keep the last list they received.

### Search, filter, and download

`SearchLog` returns up to 10000 matching line numbers. `FilterLog` returns a range of matching lines with their line numbers; it caches the position of every 1024th match per filter, so later calls scan only new lines. Both match the text with terminal escape sequences removed. `DownloadLog` streams the full log, or the merged log of a workload's current pods, to a file through a temporary file and a rename.

## Exec, attach, and port-forward

`StartExec` runs a command with a TTY through the pod's `exec` subresource (`core/exec.go`). The default command is `/bin/sh -c 'command -v bash >/dev/null 2>&1 && exec bash || exec sh'`. The executor uses the WebSocket protocol and falls back to SPDY on an upgrade failure. `StartAttach` attaches to the container's main process, requesting stdin and a TTY only when the container spec enables them, and closing it detaches without stopping the process. Output goes to a callback that the sidecar turns into binary frames; `ExecInput` and `ExecResize` carry input and terminal size.

`StartPortForward` targets a pod or a service (`core/portforward.go`). For a service, `core` resolves a ready backing pod through its EndpointSlices. When the connection to the pod fails, the forward reports `Reconnecting` with the reason, resolves a pod again with backoff, and reconnects on the same local port. Local port 0 picks a free port. Forwards last until stopped or until the process exits.

Exec, attach, and port-forward open their own upgraded connections, outside the shared HTTP client.

## Pod metrics

A per-cluster poller (`core/podmetrics.go`) lists `metrics.k8s.io` PodMetrics while any Pods view of the cluster is open, at once and then every `Options.PodMetricsInterval` (30 seconds). It lists only the namespaces of the open Pods views when none of them spans every namespace, and cluster-wide otherwise, falling back to per-namespace lists after a 403. A Pods view whose namespaces the last poll did not cover triggers an immediate poll. A failed poll keeps the last values.

Pod sources created while discovery lists the PodMetrics resource get CPU and MEM columns after Restarts, as `Quantity` cells; a pod without a sample has an empty cell with value -1. Clusters without metrics-server show no empty columns. When discovery gains or loses the metrics API, `core` starts or stops the poller and replaces each pod source whose columns no longer match; the replacement starts with the old rows, and views attach to it on their next rebuild. The usage section of a pod's overview reads the same API on demand through `Core.PodMetrics`.

## Configuration

The luns config is `~/.config/luns/config.yaml` on macOS and Linux (`core/config.go`, `core/schema.go`). `core` owns the file: frontends read it with `Config` and write it with `SetConfig`. Writes go through the `yaml.v3` node API, so comments on existing keys survive, and through a temporary file and a rename. An fsnotify watcher on the directory applies external edits live; an invalid file keeps the last valid config in effect and reports the parse error to frontends. `ParseConfig` applies the same validation, so the TUI can reject an invalid edit before writing it.

The keys are `kubeconfigs` (extra kubeconfig paths), `env.loadLoginShell` and `env.path` (see Exec plugins), `highlight` (rules), `accessibleNamespaces` (per-context namespaces to list when cluster-wide listing is forbidden), `aliases` (short names for contexts, overriding the derived ones in `core/shortnames.go`), and `fullContextNames` (show full context names instead of short names, ignoring aliases).

A highlight rule matches contexts by a glob, such as `"*"` or `"prod-*"`, and optionally a list of namespaces, such as `["team-a"]`; a rule without namespaces covers the whole cluster. The first matching rule gives a row its colour, applied in `Window` at read time so that a config change only bumps view versions. A rule with `protected: true` makes destructive actions on matching targets require the namespace name as confirmation, or the context name for a whole-cluster rule.

## Saved state and safe mode

Each frontend stores its own UI state, separate from the config. The GUI's main process writes `state.json` in the Electron user data directory (`gui/electron/state.ts`): open tabs with their GVR, namespaces, search, and sort; for pinned tabs also the selected row, scroll position, and open detail; column widths and layouts per kind; window bounds; dock height; detail width; and zoom. The file is versioned, validated field by field on load, and written atomically 500 ms after a change. A file with an unknown version or a parse error is renamed aside and the renderer shows a notice. Pinned tabs come first in the tab bar and cannot be closed until unpinned from the tab's context menu (`gui/src/lib/store.ts`). Restored tabs open whether or not their cluster is reachable, and show its state like any other view. The TUI writes `tui-state.json` and its log in `$XDG_STATE_HOME/luns`, else `~/.local/state/luns` (`tui/state.go`).

Safe mode protects against a saved state that breaks startup. `StartupCounter` increments a counter in `startup.json` at every launch. The renderer calls `healthy` 10 seconds after its first successful `hello` to the sidecar, which resets the counter (`gui/src/lib/session.ts`). After two consecutive launches that did not reach that point, the app starts in safe mode: it ignores the saved state and shows a banner. A renderer crash reloads the window, up to 5 times a minute.

## Request accounting

Every request through a cluster's HTTP client passes through `recordingTransport` (`core/requests.go`), which records the context, the operation that caused it, method, path, query, status, protocol, content type and encoding, bytes on the wire and after decompression, time to headers, total time, and the connection. Operations are labels set at the entry points with `withOp`, such as `connect`, `discovery`, `rbac`, `source <resource>`, `detail <resource>`, `owner chain`, `used by`, `pod metrics`, `log follow`, and `log history`. The transport requests gzip itself so that it can count both sizes. `Core.APIRequests(since)` returns the last 4096 records and `Core.APIRequestStats()` the sums per operation; each finished request is logged at Debug.

`luns-debug timing <context> <kind>/<namespace>/<name>` (`cmd/luns-debug/timing.go`) runs a read-only sequence against a workload and reports the requests of each step: connect, discovery and permissions, tables across all namespaces, the workload's detail with its related lists and owner chain, Used by of a ConfigMap, the workload log, a pod's detail and environment, and an idle period. `-requests` prints every request. The global flags `-page-size` and `-json` compare page sizes and encodings.

## Testing

Tests drive the public `core` API, the same one the frontends use, against a real API server, and assert on state transitions and results. Unit tests are limited to stateless functions.

- envtest. `internal/testenv` starts real `kube-apiserver` and `etcd` binaries without nodes, builds kubeconfigs with several contexts, creates namespaces and service-account tokens with chosen roles, and provides a TCP proxy that cuts or refuses connections, a fake exec credential plugin (`internal/testenv/fakeplugin`), and `LogProxy`, an HTTPS proxy that serves pod logs from memory. The core tests are grouped by milestone (`core/m1_test.go` to `core/m13_test.go`); `sidecar/sidecar_test.go` drives the sidecar with a Go WebSocket client; the TUI tests run the real Bubble Tea program on a pseudo-terminal, feed its output to a virtual terminal emulator, and assert on screen text (`tui/harness_test.go`). `make test` runs them all; `setup-envtest` downloads the binaries on first use.
- End-to-end. `core/e2e_test.go` and `tui/e2e_test.go` cover logs (waiting containers, ANSI output, merged and workload logs), exec, attach, port-forward, and the real metrics-server, which need running pods. They run when `LUNS_E2E` is set, against the cluster in `LUNS_E2E_KUBECONFIG` and `LUNS_E2E_CONTEXT` (`make test-e2e`). They create and delete objects, so they must point at a disposable local cluster such as kind.
- Memory. `core/memory_test.go` measures heap for a synced 50,000-object view against a budget, when `LUNS_MEMTEST` is set.
- GUI. Playwright for Electron (`gui/tests/`). `npm test` runs the built renderer and `npm run test:dev` the Vite dev server. The cluster tests run when `LUNS_E2E_KUBECONFIG` is set; the safe-mode test always runs, and `LUNS_E2E_APP` points it at a packaged app. A test fails if main logged a renderer error.

CI (`.github/workflows/ci.yml`) runs these jobs: `envtest` (vet, gofmt, and every envtest test with the race detector), `e2e-kind` (the end-to-end tests on kind with metrics-server), `gui` (typecheck and both Playwright runs against kind), `macos` (the Go tests, the GUI tests without a cluster, and the safe-mode test on a packaged arm64 app), `memory` (on `main` and manual runs), `package-linux` and `package-macos` (on `main`, tags, and manual runs, each testing its packages before upload), and `release` (on `v*` tags). `make ci-local` (`scripts/ci-local.sh`) reproduces the `envtest` job in a Linux container with 2 CPUs and the race detector; `COUNT`, `PKGS`, and `RUN` narrow or repeat the run.

## Open items in the code

- TODO: SUPPORT CLIENT CERTIFICATE CREDENTIALS FROM EXEC PLUGINS (`core/auth.go`).
- TODO: ENABLE THE XTERM WEBGL RENDERER BY DEFAULT (`gui/src/components/TerminalTab.tsx`); the DOM renderer is the default because the WebGL addon draws glyphs at the wrong size on high-density displays.
