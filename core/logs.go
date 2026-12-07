package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/NovelAI/luns/core/api"
)

// logStream holds one pod container log in a spill file on disk with a sparse
// line index, so memory stays bounded however long the log is. Lines are always
// fetched with timestamps; the timestamp prefix is stripped at read time when
// the user did not ask for it, and it orders lines when the full log is merged
// with the followed tail.
//
// A merged stream (LogOptions.AllContainers) reads every container of the pod
// through one source each and stores lines as "<ts> [<container>] <text>".
// A workload log reads every container of each followed pod through one
// source each and stores lines as "<ts> <source index> <text>"; see
// workloadlog.go.
type logStream struct {
	c      *Core
	id     api.LogID
	ref    api.ObjectRef
	opts   api.LogOptions
	cl     *cluster
	ctx    context.Context
	cancel context.CancelFunc
	merged bool
	// workload is set for a workload log. Its fields are guarded by mu.
	workload *workloadLog

	mu     sync.Mutex
	emitMu sync.Mutex
	// srcs holds the sources; in a workload log, every source since the
	// stream opened, indexed by logSource.index.
	srcs      []*logSource
	file      *os.File
	size      int64
	index     []int64 // byte offset of line i*logIndexStride
	lines     int
	state     api.LogState
	followers int
	err       *api.Error
	diskWarn  string
	rotated   string
	epoch     int
	prepended int
	// oldFirst is the line number, after the last full load, of the line that was first before it.
	oldFirst int
	dirty    bool
	// sentPods is the pod list of the last status event, which later events
	// leave out while it does not change.
	sentPods []api.LogPod
	fetching bool
	// t0 is when the stream opened; lines older than t0 count as history.
	t0      string
	history int
	filters map[string]*logFilter
	// ready is set once the initial lines of a merged stream are loaded.
	ready bool
	// srcFilter narrows FilterLog and SearchLog in a workload log.
	srcFilter *api.LogSourceFilter
	// A workload log loads its recent lines in the background; see
	// loadHistory. hist is the progress while it runs, histCancel stops it,
	// and histDone closes when it has returned.
	hist       *api.LogHistory
	histCancel context.CancelFunc
	histDone   chan struct{}
	// lateJoin is set once a pod that existed at open joined late, so its
	// older lines are not loaded.
	lateJoin bool
}

// logSource is the log of one container within a stream.
type logSource struct {
	container string // "" lets the API pick the default container
	// prefix is "[<container>] " in a merged pod log, "<index> " in a workload log, else nil.
	prefix []byte
	// key names the source in spill lines, as lineKey reads it back.
	key  string
	path string // the log URL path of the pod
	// ctx ends with the stream, or with the pod in a workload log.
	ctx context.Context
	// Workload logs: the pod, the index in logStream.srcs, and the start time
	// of the first request for a pod that joined after the stream opened.
	pod       *logPod
	index     int
	sinceTime string
	partial   []byte
	lastTS    string
	// skipThrough drops resumed lines at or before this timestamp.
	skipThrough string
	// firstTS is the timestamp of the first line the source wrote, which in
	// a workload log bounds the history merged in later.
	firstTS string
	waiting string // reason while the container is waiting; "" otherwise
	stopped bool   // the container will produce no more output
	loaded  bool   // merged streams: the initial fetch succeeded
	initial int    // merged streams: lines in the initial fetch
}

const logIndexStride = 1024

// OpenLog opens a log stream. It fetches the last LogTailLines lines, or the
// lines of the last SinceSeconds, and, when opts.Follow is set, keeps
// following. Status arrives as log status events. A ref to a Deployment,
// StatefulSet, DaemonSet, ReplicaSet, or Job opens a workload log, which
// merges the logs of the pods the workload selects; see workloadlog.go.
func (c *Core) OpenLog(ref api.ObjectRef, opts api.LogOptions) (api.LogID, error) {
	cl, err := c.cluster(ref.Context)
	if err != nil {
		return "", err
	}
	if opts.TailLines <= 0 {
		opts.TailLines = c.opts.LogTailLines
	}
	if opts.SinceSeconds < 0 {
		return "", &api.Error{Kind: api.ErrInvalid, Message: "sinceSeconds cannot be negative"}
	}
	f, err := c.newSpillFile()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(withOp(cl.ctx, "log"))
	l := &logStream{c: c, id: api.LogID(c.newID("l")), ref: ref, opts: opts, cl: cl, ctx: ctx, cancel: cancel, file: f, state: api.LogTail, merged: opts.AllContainers}
	if opts.SinceSeconds > 0 {
		// The window is the whole stream; there is no older part to load.
		l.state = api.LogComplete
	}
	if isWorkloadGVR(ref.GVR) {
		l.merged = true
		l.workload = newWorkloadLog()
		l.srcFilter = normalizeSourceFilter(opts.Sources)
	}
	if !l.merged {
		l.srcs = []*logSource{{container: opts.Container, ctx: ctx}}
		l.ready = true
	}
	c.mu.Lock()
	c.logs[l.id] = l
	c.mu.Unlock()
	go l.run()
	go l.emitLoop()
	return l.id, nil
}

func (c *Core) newSpillFile() (*os.File, error) {
	dir := filepath.Join(c.opts.CacheDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "log-*.txt")
	if err != nil {
		return nil, err
	}
	// The file is unlinked at once; it disappears when the stream closes or the process exits.
	_ = os.Remove(f.Name())
	return f, nil
}

func (c *Core) getLog(id api.LogID) (*logStream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.logs[id]
	if l == nil {
		return nil, &api.Error{Kind: api.ErrNotFound, Message: "no such log"}
	}
	return l, nil
}

// CloseLog ends a log stream and deletes its spill file.
func (c *Core) CloseLog(id api.LogID) {
	c.mu.Lock()
	l := c.logs[id]
	delete(c.logs, id)
	c.mu.Unlock()
	if l != nil {
		l.close()
	}
}

func (l *logStream) close() {
	l.cancel()
	l.mu.Lock()
	if l.file != nil {
		l.file.Close()
		l.file = nil
	}
	l.mu.Unlock()
}

// logQuery builds a log request for a source. initial selects the first
// request of a stream: the tail, or the SinceSeconds window.
func (l *logStream) logQuery(src *logSource, initial bool, follow bool) url.Values {
	q := url.Values{"timestamps": {"true"}}
	if src.container != "" {
		q.Set("container", src.container)
	}
	if l.opts.Previous {
		q.Set("previous", "true")
	}
	if initial {
		if l.opts.SinceSeconds > 0 {
			q.Set("sinceSeconds", strconv.Itoa(l.opts.SinceSeconds))
		} else {
			q.Set("tailLines", strconv.Itoa(l.opts.TailLines))
		}
	} else if l.opts.SinceSeconds > 0 && src.lastTS == "" {
		// A full fetch or a resume with nothing loaded still keeps to the window.
		q.Set("sinceSeconds", strconv.Itoa(l.opts.SinceSeconds))
	}
	if follow {
		q.Set("follow", "true")
	}
	return q
}

func (l *logStream) logPath() (string, error) {
	_, ref, _, err := l.c.resolveRef(l.ctx, l.ref)
	if err != nil {
		return "", err
	}
	return objectPath(ref.GVR, ref.Namespace, ref.Name) + "/log", nil
}

func (l *logStream) run() {
	l.mu.Lock()
	l.t0 = time.Now().UTC().Format(time.RFC3339Nano)
	l.mu.Unlock()
	if l.workload != nil {
		l.runWorkload()
		return
	}
	path, err := l.logPath()
	if err != nil {
		l.fail(err)
		return
	}
	l.checkDisk()
	if !l.merged {
		src := l.srcs[0]
		src.path = path
		l.runSource(src, l.logQuery(src, true, l.opts.Follow), false)
		return
	}
	srcs, err := l.c.podSources(l.ctx, l.ref)
	if err != nil {
		l.fail(err)
		return
	}
	for _, s := range srcs {
		s.path, s.ctx = path, l.ctx
	}
	if err := l.loadInitial(srcs); err != nil {
		l.fail(err)
	}
}

// loadInitial fetches the initial lines of every source of a merged stream,
// merges them by timestamp into the spill file, and starts following the
// sources. The followed streams resume after the initial lines.
func (l *logStream) loadInitial(srcs []*logSource) error {
	spills, err := l.fetchSpills(srcs, func(s *logSource) url.Values { return l.logQuery(s, true, false) }, false)
	if err != nil {
		return err
	}
	defer closeSpills(spills)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.workload == nil {
		l.srcs = srcs
	}
	complete := true
	for i, s := range srcs {
		if spills[i] != nil {
			s.loaded = true
			s.initial = spills[i].lines
		}
		if s.initial >= l.opts.TailLines {
			complete = false
		}
	}
	if l.file != nil {
		if _, err := mergeSpills(l, spills, srcs, nil, nil); err != nil {
			l.err = &api.Error{Kind: api.ErrInternal, Message: err.Error()}
		}
	}
	if complete && l.state == api.LogTail {
		l.state = api.LogComplete
		l.rotated = rotatedNote
	}
	l.ready = true
	l.dirty = true
	if !l.opts.Follow || l.opts.Previous {
		for _, s := range srcs {
			s.stopped = true
		}
		return nil
	}
	for _, s := range srcs {
		go func() { l.runSource(s, l.resumeQuery(s), s.loaded) }()
	}
	return nil
}

// podSources lists the containers of a pod, init containers first, as the
// sources of a merged stream.
func (c *Core) podSources(ctx context.Context, ref api.ObjectRef) ([]*logSource, error) {
	_, _, pod, err := c.getPod(ctx, ref)
	if err != nil {
		return nil, err
	}
	var out []*logSource
	for _, list := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for _, ct := range list {
			out = append(out, &logSource{container: ct.Name, key: ct.Name, prefix: []byte("[" + ct.Name + "] ")})
		}
	}
	if len(out) == 0 {
		return nil, &api.Error{Kind: api.ErrInvalid, Message: "pod " + ref.Name + " has no containers"}
	}
	return out, nil
}

// runSource streams one container until it produces no more output or the
// stream closes. connected says whether a request for it already succeeded.
func (l *logStream) runSource(src *logSource, q url.Values, connected bool) {
	attempt, waits := 0, 0
	for {
		resp, err := l.cl.do(src.ctx, http.MethodGet, src.path, q, "", nil)
		if err == nil {
			connected, attempt = true, 0
			before := l.lineCount()
			err = l.stream(src, resp)
			if l.lineCount() > before {
				waits = 0
			}
		}
		if src.ctx.Err() != nil {
			return
		}
		reason := ""
		code := httpCode(err)
		switch {
		case err != nil && waitingMessage(err) != "":
			// The container has not started yet, for example during ContainerCreating
			// or while init containers run. Keep retrying until it starts.
			reason = waitingMessage(err)
		case code == http.StatusNotFound:
			// The pod is gone, or the kubelet has not synced a pod scheduled a
			// moment ago and answers 404 for it. The pod decides which.
			var more bool
			reason, more, err = l.containerWait(src, err)
			if !more {
				l.stopSource(src, err, connected)
				return
			}
		case code == http.StatusBadRequest && strings.Contains(classify(err).Message, "is not available"),
			code == http.StatusBadRequest && connected && l.opts.Follow && !l.opts.Previous:
			// The kubelet has no status for the container yet ("is not
			// available"), or the container is between two restarts ("is
			// terminated"). The pod status says whether to wait.
			var more bool
			reason, more, err = l.containerWait(src, err)
			if !more {
				l.stopSource(src, err, connected)
				return
			}
		case err != nil && !connected:
			l.stopSource(src, err, false)
			return
		case err != nil:
			// A followed stream that drops is resumed from the last timestamp.
			if !l.opts.Follow {
				l.stopSource(src, nil, true)
				return
			}
			if !sleepCtx(src.ctx, l.cl.backoff(attempt)) {
				return
			}
			attempt++
			q = l.resumeQuery(src)
			continue
		case !l.opts.Follow || l.opts.Previous:
			l.stopSource(src, nil, true)
			return
		default:
			// The followed stream ended cleanly: the container stopped or has not
			// started. Resume when it restarts, unless the pod is done with it.
			var more bool
			reason, more, err = l.containerWait(src, nil)
			if !more {
				l.stopSource(src, err, connected)
				return
			}
		}
		l.setWaiting(src, reason)
		if !sleepCtx(src.ctx, waitBackoff(waits)) {
			return
		}
		waits++
		q = l.resumeQuery(src)
	}
}

// stream reads one log response of a source into the spill file.
func (l *logStream) stream(src *logSource, resp *http.Response) error {
	defer resp.Body.Close()
	l.mu.Lock()
	if l.opts.Follow {
		l.followers++
	}
	if src.pod != nil {
		src.pod.err = nil
	} else {
		l.err = nil
	}
	l.dirty = true
	l.mu.Unlock()
	// New lines end the Waiting state, and so does a stream that stays open for
	// a second without output. A restarting container's log request often
	// returns at once with no new lines; clearing the state then would make it flicker.
	clear := time.AfterFunc(time.Second, func() { l.setWaiting(src, "") })
	// A workload log holds one followed stream per container, hundreds in a
	// large workload, so their read buffers stay small.
	err := l.consume(resp.Body, 16<<10, func(b []byte) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.file != nil {
			l.appendChunkLocked(src, b)
		}
	})
	clear.Stop()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.opts.Follow {
		l.followers--
	}
	if !l.merged && l.state == api.LogTail && l.history < l.opts.TailLines {
		// The tail holds everything the API serves.
		l.state = api.LogComplete
		l.rotated = rotatedNote
	}
	if err != nil && src.ctx.Err() == nil {
		if src.pod != nil {
			src.pod.err = classify(err)
		} else {
			l.err = classify(err)
		}
	}
	l.dirty = true
	return err
}

func (l *logStream) lineCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lines
}

// resumeQuery builds the request that continues a followed source after the
// last line loaded. The timestamp check in writeLinesLocked drops the lines
// that sinceTime, which has second precision, returns again.
func (l *logStream) resumeQuery(src *logSource) url.Values {
	l.mu.Lock()
	defer l.mu.Unlock()
	if src.lastTS == "" {
		// Nothing is loaded: the container started after the stream opened, so
		// its whole log is new, or the pod joined a workload log late and its
		// lines from the time it joined are new.
		q := l.logQuery(src, false, l.opts.Follow)
		if src.sinceTime != "" {
			q.Del("sinceSeconds")
			q.Set("sinceTime", src.sinceTime)
		}
		return q
	}
	q := l.logQuery(src, false, l.opts.Follow)
	if t, err := time.Parse(time.RFC3339Nano, src.lastTS); err == nil {
		q.Set("sinceTime", t.Truncate(time.Second).Format(time.RFC3339))
	}
	src.skipThrough = src.lastTS
	return q
}

// setWaiting sets the Waiting reason of a source. An empty reason ends it.
func (l *logStream) setWaiting(src *logSource, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if src.waiting != reason {
		src.waiting = reason
		l.dirty = true
	}
}

// stopSource ends a source that will produce no more output. In a
// single-container stream, a source that never connected fails the stream;
// otherwise the loaded lines stay readable and the status carries the error,
// for example the pod's deletion.
//
// In a workload log the error belongs to the pod, and a pod that is gone is
// not an error.
func (l *logStream) stopSource(src *logSource, err error, connected bool) {
	if err != nil && !connected && !l.merged {
		l.fail(err)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	src.waiting = ""
	src.stopped = true
	switch {
	case src.pod != nil:
		if err != nil && httpCode(err) != http.StatusNotFound && classify(err).Kind != api.ErrNotFound {
			src.pod.err = classify(err)
		}
	case err != nil:
		l.err = classify(err)
	}
	l.dirty = true
}

// waitingLocked returns the Waiting reason of the stream. A merged stream
// waits while every container that may still produce output waits.
func (l *logStream) waitingLocked() string {
	if l.workload != nil {
		// Each pod reports its own waiting note; see LogPod.Waiting.
		return ""
	}
	if !l.merged {
		if len(l.srcs) == 0 {
			return ""
		}
		return l.srcs[0].waiting
	}
	reason := ""
	for _, s := range l.srcs {
		if s.stopped {
			continue
		}
		if s.waiting == "" {
			return ""
		}
		if reason == "" {
			reason = s.container + ": " + s.waiting
		}
	}
	return reason
}

// waitBackoff is the retry interval while a container is waiting: 1 s, growing to 5 s.
func waitBackoff(n int) time.Duration {
	d := time.Second
	for i := 0; i < n && d < 5*time.Second; i++ {
		d = d * 3 / 2
	}
	return min(d, 5*time.Second)
}

var httpSuffix = regexp.MustCompile(`\s*\(HTTP \d+\)$`)

// waitingMessage returns the reason from a log request that the kubelet
// refused because the container has not started, such as
// `container "app" in pod "p" is waiting to start: ContainerCreating`.
// It returns "" for any other error.
func waitingMessage(err error) string {
	if httpCode(err) != http.StatusBadRequest {
		return ""
	}
	msg := classify(err).Message
	_, rest, ok := strings.Cut(msg, "is waiting to start")
	if !ok {
		return ""
	}
	rest = strings.TrimSpace(httpSuffix.ReplaceAllString(rest, ""))
	rest = strings.TrimSpace(strings.TrimLeft(rest, ":-"))
	if rest == "" {
		return "waiting to start"
	}
	return rest
}

// containerWait looks at the pod after a followed log stream of a source
// ended or was refused with cause. It returns the reason to report while
// waiting, and more=false when the container will produce no more output:
// the pod is gone or finished, or its restart policy does not restart the
// container.
func (l *logStream) containerWait(src *logSource, cause error) (reason string, more bool, err error) {
	pod, more, err := l.podFor(src)
	if pod == nil {
		return "", more, err
	}
	if src.pod != nil && string(pod.UID) != src.pod.uid {
		// A new pod with the same name, such as a recreated StatefulSet pod,
		// replaced this one; it joins the log as a pod of its own.
		return "", false, nil
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return "", false, cause
	}
	if pod.Spec.NodeName == "" {
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason != "" {
				return "Pending: " + c.Reason, true, nil
			}
		}
		return "Pending: not scheduled to a node yet", true, nil
	}
	name := src.container
	if name == "" {
		name = defaultContainer(pod)
	}
	init := false
	var st *corev1.ContainerStatus
	for i := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[i].Name == name {
			st, init = &pod.Status.InitContainerStatuses[i], true
		}
	}
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == name {
			st = &pod.Status.ContainerStatuses[i]
		}
	}
	if !init {
		for _, ct := range pod.Spec.InitContainers {
			init = init || ct.Name == name
		}
	}
	switch {
	case st == nil && !init && !initDone(pod):
		return "PodInitializing", true, nil
	case st == nil:
		return "Pending", true, nil
	case st.State.Waiting != nil:
		if st.State.Waiting.Reason == "" {
			return "waiting to start", true, nil
		}
		return st.State.Waiting.Reason, true, nil
	case st.State.Running != nil:
		// The container restarted since the stream ended; reconnect.
		return "", true, nil
	case st.State.Terminated != nil:
		t := st.State.Terminated
		policy := pod.Spec.RestartPolicy
		if init && isSidecar(pod, name) {
			policy = corev1.RestartPolicyAlways
		} else if init && t.ExitCode == 0 {
			return "", false, cause
		}
		restarts := policy == corev1.RestartPolicyAlways || (policy == corev1.RestartPolicyOnFailure && t.ExitCode != 0) || policy == ""
		if !restarts {
			return "", false, cause
		}
		r := t.Reason
		if r == "" {
			r = fmt.Sprintf("exit code %d", t.ExitCode)
		}
		return "Terminated: " + r + ", waiting for restart", true, nil
	}
	return "Pending", true, nil
}

// podFor returns the pod of a source for containerWait. Without a pod, more
// and err are containerWait's answer. A workload log that follows reads the
// copy its pod watch keeps, and a pod that is gone ends the source without an
// error. Otherwise the pod is read from the API: NotFound ends the source
// with its error, and any other failure retries the log request.
func (l *logStream) podFor(src *logSource) (pod *corev1.Pod, more bool, err error) {
	if src.pod != nil && l.opts.Follow && !l.opts.Previous {
		l.mu.Lock()
		gone, obj := src.pod.gone, src.pod.obj
		l.mu.Unlock()
		if gone {
			return nil, false, nil
		}
		if obj != nil {
			return obj, true, nil
		}
	}
	podRef := l.ref
	if src.pod != nil {
		podRef = api.ObjectRef{Context: l.ref.Context, GVR: gvrPods, Namespace: l.workload.namespace, Name: src.pod.name}
	}
	_, ref, _, err := l.c.resolveRef(src.ctx, podRef)
	if err != nil {
		return nil, false, err
	}
	raw, err := l.cl.readObject(src.ctx, ref)
	if httpCode(err) == http.StatusNotFound {
		return nil, false, classify(err)
	}
	if err != nil {
		return nil, true, nil
	}
	pod = &corev1.Pod{}
	if err := json.Unmarshal(raw, pod); err != nil {
		return nil, false, err
	}
	return pod, true, nil
}

// initDone reports whether every regular init container finished successfully.
func initDone(p *corev1.Pod) bool {
	done := 0
	for _, cs := range p.Status.InitContainerStatuses {
		if (cs.State.Terminated != nil && cs.State.Terminated.ExitCode == 0) || isSidecar(p, cs.Name) {
			done++
		}
	}
	return done >= len(p.Spec.InitContainers)
}

// defaultContainer picks the container the API serves when the log request names none.
func defaultContainer(p *corev1.Pod) string {
	if n := p.Annotations["kubectl.kubernetes.io/default-container"]; n != "" {
		return n
	}
	if len(p.Spec.Containers) > 0 {
		return p.Spec.Containers[0].Name
	}
	return ""
}

const rotatedNote = "The API serves only the node's current log file. Older output rotated by the kubelet is not available."

// consume reads a log body with a buffer of size bytes and passes chunks to sink.
func (l *logStream) consume(r io.Reader, size int, sink func([]byte)) error {
	buf := make([]byte, size)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			sink(buf[:n])
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// appendChunkLocked appends raw log bytes of a source to the spill file.
// Only complete lines are written; a partial line waits for its newline.
func (l *logStream) appendChunkLocked(src *logSource, b []byte) {
	data := b
	if len(src.partial) > 0 {
		data = append(src.partial, b...)
		src.partial = nil
	}
	last := bytes.LastIndexByte(data, '\n')
	if last < 0 {
		src.partial = append([]byte(nil), data...)
		return
	}
	complete := data[:last+1]
	if rest := data[last+1:]; len(rest) > 0 {
		src.partial = append([]byte(nil), rest...)
	}
	l.writeLinesLocked(src, complete)
}

// flushPartialLocked writes the last line of a finished response that had no newline.
func (l *logStream) flushPartialLocked(src *logSource) {
	if len(src.partial) > 0 {
		l.writeLinesLocked(src, append(src.partial, '\n'))
		src.partial = nil
	}
}

// writeLinesLocked writes complete lines and updates the index. A source with
// a prefix inserts it after the timestamp. A nil source writes the lines as
// they are.
func (l *logStream) writeLinesLocked(src *logSource, complete []byte) {
	start := 0
	var buf []byte
	for start < len(complete) {
		nl := bytes.IndexByte(complete[start:], '\n')
		line := complete[start : start+nl+1]
		ts, _, _ := strings.Cut(string(line[:min(len(line), 40)]), " ")
		start += nl + 1
		if src != nil {
			if src.skipThrough != "" {
				if ts <= src.skipThrough {
					continue
				}
				src.skipThrough = ""
			}
			if src.firstTS == "" {
				src.firstTS = ts
			}
			src.lastTS = ts
			src.waiting = ""
			if src.prefix != nil {
				buf = buf[:0]
				if sp := bytes.IndexByte(line, ' '); sp >= 0 {
					buf = append(append(append(buf, line[:sp+1]...), src.prefix...), line[sp+1:]...)
				} else {
					buf = append(append(buf, src.prefix...), line...)
				}
				line = buf
			}
		}
		if l.t0 != "" && ts < l.t0 {
			l.history++
		}
		if l.lines%logIndexStride == 0 {
			l.index = append(l.index, l.size)
		}
		if _, err := l.file.WriteAt(line, l.size); err != nil {
			l.err = &api.Error{Kind: api.ErrInternal, Message: "writing log spill file: " + err.Error()}
			return
		}
		l.size += int64(len(line))
		l.lines++
	}
	if l.lines%10000 < 64 && l.id != "" {
		go l.checkDisk()
	}
	l.dirty = true
}

func (l *logStream) checkDisk() {
	var st syscall.Statfs_t
	if syscall.Statfs(l.c.opts.CacheDir, &st) != nil {
		return
	}
	free := uint64(st.Bavail) * uint64(st.Bsize)
	l.mu.Lock()
	defer l.mu.Unlock()
	warn := ""
	if free < l.c.opts.DiskWarnBytes {
		warn = fmt.Sprintf("only %.1f GiB free in %s, where log spill files are stored", float64(free)/(1<<30), l.c.opts.CacheDir)
	}
	if warn != l.diskWarn {
		l.diskWarn = warn
		l.dirty = true
	}
}

func (l *logStream) fail(err error) {
	l.mu.Lock()
	l.state = api.LogFailed
	l.err = classify(err)
	for _, s := range l.srcs {
		s.waiting = ""
	}
	l.dirty = true
	l.mu.Unlock()
}

// emitLoop publishes status at most every 100ms while something changed. An
// event leaves out the pod list of a workload log while it is the same as in
// the previous event, so that a log of many pods does not resend the list
// with every batch of lines.
func (l *logStream) emitLoop() {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-t.C:
			l.emit()
		}
	}
}

// emit publishes a status event if something changed since the last one.
// emitMu keeps events in the order of their Seq.
func (l *logStream) emit() {
	l.emitMu.Lock()
	defer l.emitMu.Unlock()
	l.mu.Lock()
	dirty := l.dirty
	l.dirty = false
	var st api.LogStatus
	if dirty {
		st = l.statusLocked()
		if l.workload != nil {
			if l.sentPods != nil && samePods(st.Pods, l.sentPods) {
				st.Pods = nil
			} else {
				l.sentPods = st.Pods
				if l.sentPods == nil {
					l.sentPods = []api.LogPod{}
				}
			}
		}
	}
	l.mu.Unlock()
	if dirty {
		l.c.publish(api.Event{Type: api.EvLogStatus, LogStatus: &st})
	}
}

func (l *logStream) statusLocked() api.LogStatus {
	st := api.LogStatus{
		ID: l.id, Seq: l.c.nextSeq(), State: l.state, Lines: l.lines, Following: l.followers > 0, Error: l.err,
		DiskWarning: l.diskWarn, RotatedNote: l.rotated, Epoch: l.epoch, Prepended: l.prepended, OldFirstLine: l.oldFirst,
	}
	// Waiting replaces Tail and Complete only; a full fetch in progress and a failure take precedence.
	if w := l.waitingLocked(); w != "" && (l.state == api.LogTail || l.state == api.LogComplete) {
		st.State = api.LogWaiting
		st.WaitingReason = w
	}
	if l.workload != nil {
		st.Pods = l.workload.podsLocked()
		if f := l.srcFilter; f != nil {
			st.Sources = &api.LogSourceFilter{Pods: f.Pods, Containers: f.Containers}
		}
		if l.hist != nil {
			h := *l.hist
			st.History = &h
		}
	}
	return st
}

// LogStatus returns the status of a log stream.
func (c *Core) LogStatus(id api.LogID) (api.LogStatus, error) {
	l, err := c.getLog(id)
	if err != nil {
		return api.LogStatus{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.statusLocked(), nil
}

// LoadFullLog fetches the full available log in the background and merges it
// with the lines already loaded. Frontends call it when the user scrolls above
// the first loaded line. The status reports Epoch+1, the number of lines
// prepended, and the new line number of the old first line, so a frontend
// can keep its scroll position. A stream of a
// SinceSeconds window is complete already, so the call does nothing.
func (c *Core) LoadFullLog(id api.LogID) error {
	l, err := c.getLog(id)
	if err != nil {
		return err
	}
	l.mu.Lock()
	if l.state == api.LogComplete || l.state == api.LogFetching || l.fetching || !l.ready {
		l.mu.Unlock()
		return nil
	}
	l.fetching = true
	prevState := l.state
	l.state = api.LogFetching
	l.dirty = true
	l.mu.Unlock()
	go l.fetchFull(prevState)
	return nil
}

// fetchSpills fetches one response per source into its own spill stream,
// without prefixes, several sources at a time. With strict set, any error
// fails the whole fetch. Otherwise a source that fails, such as a container
// that has not started, gives a nil spill.
func (l *logStream) fetchSpills(srcs []*logSource, query func(*logSource) url.Values, strict bool) ([]*logStream, error) {
	spills := make([]*logStream, len(srcs))
	errs := make([]error, len(srcs))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, s := range srcs {
		l.mu.Lock()
		q := query(s)
		l.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			spills[i], errs[i] = l.fetchSpill(l.ctx, s.path, q)
		}()
	}
	wg.Wait()
	if strict {
		for _, err := range errs {
			if err != nil {
				closeSpills(spills)
				return nil, err
			}
		}
	}
	return spills, nil
}

// fetchSpill fetches one log response into a spill stream of its own.
func (l *logStream) fetchSpill(ctx context.Context, path string, q url.Values) (*logStream, error) {
	resp, err := l.cl.do(ctx, http.MethodGet, path, q, "", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	f, err := l.c.newSpillFile()
	if err != nil {
		return nil, err
	}
	sp := &logStream{c: l.c, file: f}
	tmp := &logSource{}
	if err := l.consume(resp.Body, 64<<10, func(b []byte) { sp.appendChunkLocked(tmp, b) }); err != nil {
		f.Close()
		return nil, err
	}
	sp.flushPartialLocked(tmp)
	sp.srcs = []*logSource{tmp}
	return sp, nil
}

func closeSpills(spills []*logStream) {
	for _, s := range spills {
		if s != nil && s.file != nil {
			s.file.Close()
		}
	}
}

// mergeSpills writes the lines of the spills into dst in timestamp order,
// each through the matching writer source, which adds its prefix. Equal
// timestamps keep source order.
//
// With an anchor, a spill line as it would be written with its prefix, it
// returns the line number in dst of the first line equal to the anchor. When
// no line equals it, as when the anchor's line rotated out of the node's log
// file, it returns the number of the first line with a later timestamp, or
// the number of lines written.
//
// until, when not nil, ends spill i at its first line with a timestamp at or
// after until[i]; an empty entry reads the whole spill.
func mergeSpills(dst *logStream, spills []*logStream, writers []*logSource, anchor []byte, until []string) (int, error) {
	type head struct {
		r     *bufio.Reader
		line  []byte
		ts    string
		until string
	}
	heads := make([]*head, len(spills))
	next := func(h *head) error {
		line, err := h.r.ReadBytes('\n')
		if len(line) == 0 {
			h.line = nil
			if err == io.EOF {
				return nil
			}
			return err
		}
		h.line = line
		h.ts, _, _ = strings.Cut(string(line[:min(len(line), 40)]), " ")
		if h.until != "" && h.ts >= h.until {
			h.line = nil
		}
		return nil
	}
	for i, sp := range spills {
		if sp == nil || sp.lines == 0 {
			continue
		}
		heads[i] = &head{r: bufio.NewReaderSize(io.NewSectionReader(sp.file, 0, sp.size), 64<<10)}
		if i < len(until) {
			heads[i].until = until[i]
		}
		if err := next(heads[i]); err != nil {
			return 0, err
		}
	}
	anchorTS, _, _ := strings.Cut(string(anchor[:min(len(anchor), 40)]), " ")
	exact, later := -1, -1
	for {
		best := -1
		for i, h := range heads {
			if h != nil && h.line != nil && (best < 0 || h.ts < heads[best].ts) {
				best = i
			}
		}
		if best < 0 {
			switch {
			case exact >= 0:
				return exact, nil
			case later >= 0:
				return later, nil
			}
			return dst.lines, nil
		}
		h := heads[best]
		if anchor != nil && exact < 0 {
			switch {
			case h.ts == anchorTS && sameWritten(h.line, writers[best], anchor):
				exact = dst.lines
			case later < 0 && h.ts > anchorTS:
				later = dst.lines
			}
		}
		dst.writeLinesLocked(writers[best], h.line)
		if err := next(h); err != nil {
			return 0, err
		}
	}
}

// sameWritten reports whether line, written through w, gives the spill line want.
func sameWritten(line []byte, w *logSource, want []byte) bool {
	if w == nil || w.prefix == nil {
		return bytes.Equal(line, want)
	}
	sp := bytes.IndexByte(line, ' ')
	if sp < 0 {
		return false
	}
	ts, rest := line[:sp+1], line[sp+1:]
	return len(want) == len(line)+len(w.prefix) && bytes.HasPrefix(want, ts) &&
		bytes.HasPrefix(want[len(ts):], w.prefix) && bytes.Equal(want[len(ts)+len(w.prefix):], rest)
}

func (l *logStream) fetchFull(prevState api.LogState) {
	defer func() {
		l.mu.Lock()
		l.fetching = false
		l.dirty = true
		l.mu.Unlock()
	}()
	abort := func(err error) {
		l.mu.Lock()
		l.state = prevState
		l.err = classify(err)
		l.mu.Unlock()
	}
	// The full log supersedes the recent lines a workload log may still be loading.
	l.stopHistory()
	var srcs []*logSource
	if !l.merged {
		path, err := l.logPath()
		if err != nil {
			l.fail(err)
			return
		}
		srcs = []*logSource{{container: l.opts.Container, path: path}}
	} else {
		// The pods that are gone cannot be fetched; their lines stay as loaded.
		l.mu.Lock()
		for _, s := range l.srcs {
			if s.pod == nil || !s.pod.gone {
				srcs = append(srcs, s)
			}
		}
		l.mu.Unlock()
	}
	spills, err := l.fetchSpills(srcs, func(s *logSource) url.Values {
		q := l.logQuery(s, false, false)
		q.Del("sinceSeconds")
		return q
	}, !l.merged)
	if err != nil {
		abort(err)
		return
	}
	// cutoff holds the last timestamp of each source in the full fetch. Lines
	// of the current file newer than that were followed after the fetch, and
	// lines of a source without a cutoff are not in the fetch at all.
	cutoff := map[string]string{}
	for i, s := range srcs {
		if spills[i] != nil {
			cutoff[s.key] = spills[i].srcs[0].lastTS
		}
	}
	keep := func(line []byte) bool {
		ts, rest, _ := strings.Cut(string(line[:min(len(line), 300)]), " ")
		c, ok := cutoff[l.lineKey(rest)]
		return !ok || ts > c
	}
	if !l.merged {
		l.swapFull(spills[0], 0, keep, prevState, -1)
		return
	}

	// A merged stream merges the full fetch of every source with the kept
	// lines of the current file by timestamp. Lines that arrive during the
	// merge are appended after it.
	kf, err := l.c.newSpillFile()
	if err != nil {
		closeSpills(spills)
		abort(err)
		return
	}
	kept := &logStream{c: l.c, file: kf}
	l.mu.Lock()
	if l.file == nil {
		l.mu.Unlock()
		kf.Close()
		closeSpills(spills)
		return
	}
	// anchor is the current first line; the merge finds where it lands.
	var anchor []byte
	err = l.scanLocked(0, func(i int, line []byte) bool {
		if i == 0 {
			anchor = slices.Clone(line)
		}
		if keep(line) {
			kept.writeLinesLocked(nil, line)
		}
		return true
	})
	mark := l.lines
	l.mu.Unlock()
	nf, err2 := l.c.newSpillFile()
	if err == nil {
		err = err2
	}
	if err != nil {
		kf.Close()
		closeSpills(spills)
		abort(err)
		return
	}
	full := &logStream{c: l.c, file: nf}
	writers := make([]*logSource, len(srcs)+1)
	for i, s := range srcs {
		writers[i] = &logSource{prefix: s.prefix}
	}
	oldFirst, err := mergeSpills(full, append(spills, kept), writers, anchor, nil)
	closeSpills(spills)
	kf.Close()
	if err != nil {
		nf.Close()
		abort(err)
		return
	}
	l.swapFull(full, mark, keep, prevState, oldFirst)
}

// swapFull replaces the spill file with full after appending the lines of the
// current file from line number from that keep accepts. oldFirst is the line
// number in full of the current first line, or -1 when every line of the
// current file follows the lines that full adds, as in a single-container log.
func (l *logStream) swapFull(full *logStream, from int, keep func([]byte) bool, prevState api.LogState, oldFirst int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		full.file.Close()
		return
	}
	err := l.scanLocked(from, func(_ int, line []byte) bool {
		if keep(line) {
			full.writeLinesLocked(nil, line)
		}
		return true
	})
	if err != nil {
		full.file.Close()
		l.err = &api.Error{Kind: api.ErrInternal, Message: err.Error()}
		l.state = prevState
		return
	}
	l.file.Close()
	// Prepended counts every line the full log adds. In a merged log some of
	// them land between old lines, so oldFirst comes from the merge instead.
	l.prepended = max(0, full.lines-l.lines)
	l.oldFirst = oldFirst
	if oldFirst < 0 {
		l.oldFirst = l.prepended
	}
	l.file, l.size, l.index, l.lines = full.file, full.size, full.index, full.lines
	l.epoch++
	l.state = api.LogComplete
	l.rotated = rotatedNote
	l.err = nil
	l.filters = nil
}

// lineKey returns the key of the source of a spill line from the text after
// its timestamp: the container in a merged pod log, the source index in a
// workload log, and "" otherwise.
func (l *logStream) lineKey(rest string) string {
	switch {
	case l.workload != nil:
		k, _, _ := strings.Cut(rest, " ")
		return k
	case l.merged && strings.HasPrefix(rest, "["):
		k, _, _ := strings.Cut(rest[1:], "] ")
		return k
	}
	return ""
}

// scanLocked calls fn for each line from line number from.
func (l *logStream) scanLocked(from int, fn func(i int, line []byte) bool) error {
	if from >= l.lines || l.file == nil {
		return nil
	}
	blk := from / logIndexStride
	off := l.index[blk]
	r := bufio.NewReaderSize(io.NewSectionReader(l.file, off, l.size-off), 64<<10)
	for i := blk * logIndexStride; i < l.lines; i++ {
		line, err := r.ReadBytes('\n')
		if err != nil && len(line) == 0 {
			return nil
		}
		if i >= from && !fn(i, line) {
			return nil
		}
	}
	return nil
}

func (l *logStream) displayLine(raw []byte) string {
	s := strings.TrimRight(string(raw), "\r\n")
	if !l.opts.Timestamps {
		if _, rest, ok := strings.Cut(s, " "); ok {
			return rest
		}
	}
	return s
}

// LogLines returns lines [offset, offset+limit) of a log stream. limit is capped at 5000.
func (c *Core) LogLines(id api.LogID, offset, limit int) (api.LogLines, error) {
	l, err := c.getLog(id)
	if err != nil {
		return api.LogLines{}, err
	}
	limit = min(max(limit, 0), 5000)
	offset = max(offset, 0)
	l.mu.Lock()
	defer l.mu.Unlock()
	out := api.LogLines{ID: id, Offset: offset, Total: l.lines, Epoch: l.epoch, Lines: []string{}}
	page := l.newPageSources()
	err = l.scanLocked(offset, func(i int, line []byte) bool {
		if i >= offset+limit {
			return false
		}
		text, src := l.splitLine(line)
		out.Lines = append(out.Lines, text)
		page.add(src)
		return true
	})
	out.Sources, out.SourceIndex = page.result()
	return out, err
}

// searchRegexp compiles a search spec. An empty query gives nil, which matches everything.
func searchRegexp(s api.SearchSpec) (*regexp.Regexp, error) {
	if s.Query == "" {
		return nil, nil
	}
	pat := s.Query
	if !s.Regex {
		pat = regexp.QuoteMeta(pat)
	}
	if !s.CaseSensitive {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, &api.Error{Kind: api.ErrInvalid, Message: "invalid regex: " + err.Error()}
	}
	return re, nil
}

// SearchLog returns the line numbers matching a search, up to 10000 matches.
// In a workload log, only lines of the sources that SetLogSources chose match.
// It matches the text with terminal escape sequences removed, so a search for
// a word finds it inside coloured output. LogLines keeps the sequences.
func (c *Core) SearchLog(id api.LogID, s api.SearchSpec) (api.LogSearchResult, error) {
	l, err := c.getLog(id)
	if err != nil {
		return api.LogSearchResult{}, err
	}
	re, err := searchRegexp(s)
	if err != nil {
		return api.LogSearchResult{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	res := api.LogSearchResult{ID: id, Epoch: l.epoch, Matches: []int{}}
	err = l.scanLocked(0, func(i int, line []byte) bool {
		text, src := l.splitLine(line)
		if !l.keepSourceLocked(src) {
			return true
		}
		if re == nil || re.MatchString(stripANSI(text)) {
			if len(res.Matches) >= 10000 {
				res.Truncated = true
				return false
			}
			res.Matches = append(res.Matches, i)
		}
		return true
	})
	return res, err
}

// logFilter caches where the matches of one filter lie in a log: the line
// number of every logIndexStride-th match and the number of matches in the
// lines scanned so far. Memory grows with the match count divided by the
// stride, not with the log.
type logFilter struct {
	re      *regexp.Regexp
	inverse bool
	epoch   int
	scanned int
	count   int
	sparse  []int
}

// match reports whether a spill line passes the filter and the source filter
// of a workload log. It returns the line's display text and source index.
func (f *logFilter) match(l *logStream, line []byte) (bool, string, int) {
	text, src := l.splitLine(line)
	if !l.keepSourceLocked(src) {
		return false, text, src
	}
	if f.re == nil {
		return true, text, src
	}
	return f.re.MatchString(stripANSI(text)) != f.inverse, text, src
}

// FilterLog returns lines [offset, offset+limit) of the lines of a log that
// match s, with their line numbers in the log, and the number of matching
// lines. Inverse keeps the lines that do not match; an empty query keeps every
// line. It matches the text without escape sequences, as SearchLog does. The
// first call for a filter scans the whole log; later calls scan only the
// lines appended since and read the requested range from the nearest cached
// match position. limit is capped at 5000. In a workload log, only lines of
// the sources that SetLogSources chose match.
func (c *Core) FilterLog(id api.LogID, s api.SearchSpec, offset, limit int) (api.LogFilterLines, error) {
	l, err := c.getLog(id)
	if err != nil {
		return api.LogFilterLines{}, err
	}
	re, err := searchRegexp(s)
	if err != nil {
		return api.LogFilterLines{}, err
	}
	limit = min(max(limit, 0), 5000)
	offset = max(offset, 0)
	l.mu.Lock()
	defer l.mu.Unlock()
	key := fmt.Sprintf("%t|%t|%t|%s", s.Regex, s.CaseSensitive, s.Inverse && re != nil, s.Query)
	f := l.filters[key]
	if f == nil || f.epoch != l.epoch {
		if l.filters == nil || len(l.filters) >= 8 {
			l.filters = map[string]*logFilter{}
		}
		f = &logFilter{re: re, inverse: s.Inverse, epoch: l.epoch}
		l.filters[key] = f
	}
	if f.scanned < l.lines {
		err = l.scanLocked(f.scanned, func(i int, line []byte) bool {
			if ok, _, _ := f.match(l, line); ok {
				if f.count%logIndexStride == 0 {
					f.sparse = append(f.sparse, i)
				}
				f.count++
			}
			return true
		})
		if err != nil {
			return api.LogFilterLines{}, err
		}
		f.scanned = l.lines
	}
	out := api.LogFilterLines{ID: id, Offset: offset, Total: f.count, Epoch: l.epoch, Lines: []string{}, Numbers: []int{}}
	if offset >= f.count || limit == 0 {
		return out, nil
	}
	skip := offset % logIndexStride
	page := l.newPageSources()
	err = l.scanLocked(f.sparse[offset/logIndexStride], func(i int, line []byte) bool {
		if i >= f.scanned {
			return false
		}
		ok, text, src := f.match(l, line)
		if !ok {
			return true
		}
		if skip > 0 {
			skip--
			return true
		}
		out.Lines = append(out.Lines, text)
		out.Numbers = append(out.Numbers, i)
		page.add(src)
		return len(out.Lines) < limit
	})
	out.Sources, out.SourceIndex = page.result()
	return out, err
}

// DownloadLog streams the full available log of a pod container to a file.
// With AllContainers it writes the merged log of every container, ordered by
// timestamp, with the container prefix on each line. For a workload ref it
// writes the merged log of the pods a workload log would follow; see
// downloadWorkload.
func (c *Core) DownloadLog(ctx context.Context, ref api.ObjectRef, opts api.LogOptions, path string) error {
	ctx = withOp(ctx, "log download")
	if isWorkloadGVR(ref.GVR) {
		return c.downloadWorkload(ctx, ref, opts, path)
	}
	cl, ref, _, err := c.resolveRef(ctx, ref)
	if err != nil {
		return err
	}
	if opts.AllContainers {
		return c.downloadMerged(ctx, cl, ref, opts, path)
	}
	q := url.Values{}
	if opts.Container != "" {
		q.Set("container", opts.Container)
	}
	if opts.Previous {
		q.Set("previous", "true")
	}
	if opts.Timestamps {
		q.Set("timestamps", "true")
	}
	if opts.SinceSeconds > 0 {
		q.Set("sinceSeconds", strconv.Itoa(opts.SinceSeconds))
	}
	resp, err := cl.do(ctx, http.MethodGet, objectPath(ref.GVR, ref.Namespace, ref.Name)+"/log", q, "", nil)
	if err != nil {
		return classify(err)
	}
	defer resp.Body.Close()
	return writeFileAtomic(path, func(w io.Writer) error {
		_, err := io.Copy(w, resp.Body)
		return err
	})
}

func (c *Core) downloadMerged(ctx context.Context, cl *cluster, ref api.ObjectRef, opts api.LogOptions, path string) error {
	srcs, err := c.podSources(ctx, ref)
	if err != nil {
		return err
	}
	l := &logStream{c: c, ref: ref, opts: opts, cl: cl, ctx: ctx, merged: true}
	for _, s := range srcs {
		s.path, s.ctx = objectPath(ref.GVR, ref.Namespace, ref.Name)+"/log", ctx
	}
	return l.downloadSources(srcs, path)
}

// downloadSources fetches the full log of every source, merges them by
// timestamp, and writes the display lines to a file. A workload log writes
// "[<short>/<container>] " before each line and applies its source filter.
func (l *logStream) downloadSources(srcs []*logSource, path string) error {
	spills, err := l.fetchSpills(srcs, func(s *logSource) url.Values { return l.logQuery(s, false, false) }, false)
	if err != nil {
		return classify(err)
	}
	f, err := l.c.newSpillFile()
	if err != nil {
		closeSpills(spills)
		return err
	}
	l.file = f
	defer f.Close()
	_, err = mergeSpills(l, spills, srcs, nil, nil)
	closeSpills(spills)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, func(w io.Writer) error {
		bw := bufio.NewWriterSize(w, 64<<10)
		var werr error
		if err := l.scanLocked(0, func(_ int, line []byte) bool {
			text, src := l.splitLine(line)
			if !l.keepSourceLocked(src) {
				return true
			}
			if src >= 0 {
				s := l.srcs[src]
				text = "[" + s.pod.short + "/" + s.container + "] " + text
			}
			_, werr = bw.WriteString(text + "\n")
			return werr == nil
		}); err != nil {
			return err
		}
		if werr != nil {
			return werr
		}
		return bw.Flush()
	})
}

// writeFileAtomic writes a file through a temporary file and a rename.
func writeFileAtomic(path string, write func(io.Writer) error) error {
	tmp := path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := write(f); err != nil {
		f.Close()
		os.Remove(tmp)
		return classify(err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// stripANSI removes terminal escape sequences: CSI sequences such as SGR
// colours, string sequences such as OSC hyperlinks, and short escapes such as
// charset selection.
func stripANSI(s string) string {
	if strings.IndexByte(s, 0x1b) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			break
		}
		j := i + 2
		switch s[i+1] {
		case '[':
			// Parameter and intermediate bytes, then one final byte in 0x40-0x7e.
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			j++
		case ']', 'P', 'X', '^', '_':
			// OSC, DCS, SOS, PM, and APC end with BEL or ST (ESC \).
			for j < len(s) {
				if s[j] == 0x07 {
					j++
					break
				}
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
		default:
			// Intermediate bytes, then one final byte.
			j = i + 1
			for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
				j++
			}
			j++
		}
		i = j
	}
	return b.String()
}
