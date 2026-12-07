package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/NovelAI/luns/core/api"
)

// cluster is the connection to one kubeconfig context.
type cluster struct {
	c      *Core
	name   string
	ctx    context.Context
	cancel context.CancelFunc
	retry  chan struct{}
	// discoveryMu serializes discovery refreshes, so that a refresh that
	// fetched older data never finishes after one that fetched newer data.
	discoveryMu sync.Mutex

	mu        sync.Mutex
	base      api.ClusterState
	baseErr   *api.Error
	retryAt   *time.Time
	authMsg   string
	version   string
	lastState api.ClusterState
	lastErr   string
	changed   chan struct{}

	restCfg    *rest.Config
	httpClient *http.Client
	host       string
	defaultNS  string
	dyn        dynamic.Interface
	kube       kubernetes.Interface
	auth       *execAuth

	resources    []api.ResourceKind
	resStale     bool
	resGen       int
	kindIndex    map[string]api.ResourceKind // "group/Kind" -> resource
	sources      map[sourceKey]*source
	sourceHealth map[*source]*api.Error
	rbacDone     bool

	// readsMu guards reads, the object reads in progress that others can share.
	readsMu sync.Mutex
	reads   map[string]*sharedRead

	// metricsMu guards metrics. It may be taken with v.mu held, never the other way round.
	metricsMu sync.Mutex
	metrics   podMetricsPoller
}

func newCluster(c *Core, name string) *cluster {
	ctx, cancel := context.WithCancel(c.ctx)
	return &cluster{
		c:            c,
		name:         name,
		ctx:          ctx,
		cancel:       cancel,
		retry:        make(chan struct{}, 1),
		base:         api.ClusterConnecting,
		changed:      make(chan struct{}),
		sources:      map[sourceKey]*source{},
		sourceHealth: map[*source]*api.Error{},
	}
}

func (cl *cluster) start() { go cl.run() }

func (cl *cluster) shutdown() {
	cl.cancel()
	cl.mu.Lock()
	srcs := make([]*source, 0, len(cl.sources))
	for _, s := range cl.sources {
		srcs = append(srcs, s)
	}
	cl.sources = map[sourceKey]*source{}
	auth := cl.auth
	cl.mu.Unlock()
	for _, s := range srcs {
		s.stop()
	}
	if auth != nil {
		auth.cancel()
	}
	// Wait for a discovery refresh in progress, so that nothing writes to the cache directory after
	// Close returns.
	cl.discoveryMu.Lock()
	cl.discoveryMu.Unlock() //nolint:staticcheck // the lock is taken only to wait for the holder
}

func (cl *cluster) retryNow() {
	select {
	case cl.retry <- struct{}{}:
	default:
	}
}

func (cl *cluster) cancelAuth() {
	cl.mu.Lock()
	a := cl.auth
	cl.mu.Unlock()
	if a != nil {
		a.cancel()
	}
}

// notifyLocked wakes waiters and publishes a context event if the visible state changed.
func (cl *cluster) notifyLocked() {
	close(cl.changed)
	cl.changed = make(chan struct{})
}

func (cl *cluster) emit() {
	cl.mu.Lock()
	cl.notifyLocked()
	st, err := cl.stateLocked()
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	same := st == cl.lastState && errText == cl.lastErr
	cl.lastState, cl.lastErr = st, errText
	cl.mu.Unlock()
	if same && st != api.ClusterAuthWaiting {
		return
	}
	info := cl.c.contextInfo(cl.name)
	cl.c.publish(api.Event{Type: api.EvContext, Context: &info})
	cl.c.clusterStateChanged(cl)
}

// stateLocked combines the connection state with source health.
func (cl *cluster) stateLocked() (api.ClusterState, *api.Error) {
	if cl.base != api.ClusterReady {
		if cl.authMsg != "" && cl.base == api.ClusterConnecting {
			return api.ClusterAuthWaiting, nil
		}
		return cl.base, cl.baseErr
	}
	if cl.authMsg != "" {
		return api.ClusterAuthWaiting, nil
	}
	var degraded *api.Error
	for _, e := range cl.sourceHealth {
		if e == nil {
			continue
		}
		if e.Kind == api.ErrAuth {
			return api.ClusterFailed, e
		}
		if e.Kind == api.ErrUnreachable || e.Kind == api.ErrServer {
			degraded = e
		}
	}
	if degraded != nil {
		return api.ClusterDegraded, degraded
	}
	return api.ClusterReady, nil
}

func (cl *cluster) state() (api.ClusterState, *api.Error) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return cl.stateLocked()
}

func (cl *cluster) fillInfo(info *api.ContextInfo) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	info.State, info.Error = cl.stateLocked()
	if info.State == api.ClusterFailed && cl.base == api.ClusterFailed {
		info.RetryAt = cl.retryAt
	}
	info.AuthMessage = cl.authMsg
	info.ServerVersion = cl.version
}

func (cl *cluster) setBase(st api.ClusterState, err *api.Error, retryAt *time.Time) {
	cl.mu.Lock()
	cl.base, cl.baseErr, cl.retryAt = st, err, retryAt
	cl.mu.Unlock()
	cl.emit()
}

func (cl *cluster) setSourceHealth(s *source, err *api.Error) {
	cl.mu.Lock()
	prev, had := cl.sourceHealth[s]
	if had && ((prev == nil) == (err == nil)) && (prev == nil || (prev.Kind == err.Kind && prev.Message == err.Message)) {
		cl.mu.Unlock()
		return
	}
	cl.sourceHealth[s] = err
	cl.mu.Unlock()
	cl.emit()
}

func (cl *cluster) dropSourceHealth(s *source) {
	cl.mu.Lock()
	_, had := cl.sourceHealth[s]
	delete(cl.sourceHealth, s)
	cl.mu.Unlock()
	if had {
		cl.emit()
	}
}

func (cl *cluster) backoff(attempt int) time.Duration {
	d := cl.c.opts.RetryBase << min(attempt, 10)
	if d > cl.c.opts.RetryMax {
		d = cl.c.opts.RetryMax
	}
	return d + time.Duration(rand.Int64N(int64(d)/5+1))
}

func (cl *cluster) run() {
	for attempt := 0; ; attempt++ {
		cl.setBase(api.ClusterConnecting, nil, nil)
		err := cl.setup()
		if err == nil {
			break
		}
		if cl.ctx.Err() != nil {
			return
		}
		ae := classify(err)
		wait := cl.backoff(attempt)
		at := time.Now().Add(wait)
		cl.setBase(api.ClusterFailed, ae, &at)
		cl.c.log.Info("cluster connect failed", "context", cl.name, "err", ae)
		select {
		case <-cl.ctx.Done():
			return
		case <-cl.retry:
		case <-time.After(wait):
		}
	}
	cl.setBase(api.ClusterReady, nil, nil)
	cl.loadDiscovery()
}

// setup builds clients and probes the API server.
func (cl *cluster) setup() error {
	cfg, execCfg, ns, err := cl.c.kube.restConfig(cl.name)
	if err != nil {
		return err
	}
	var auth *execAuth
	if execCfg != nil {
		auth = newExecAuth(execCfg, cl.c.pluginEnv, &cl.c.opts,
			func(msg string) {
				cl.mu.Lock()
				cl.authMsg = msg
				cl.mu.Unlock()
				cl.emit()
			},
			func() {
				cl.mu.Lock()
				had := cl.authMsg != ""
				cl.authMsg = ""
				cl.mu.Unlock()
				if had {
					cl.emit()
				}
			})
		cfg.WrapTransport = auth.wrap
	}
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return &api.Error{Kind: api.ErrInvalid, Message: "building HTTP client: " + err.Error()}
	}
	httpClient.Transport = &recordingTransport{log: cl.c.reqs, cluster: cl.name, next: httpClient.Transport}
	dyn, err := dynamic.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return err
	}
	host := cfg.Host
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	host = strings.TrimRight(host, "/")
	if ns == "" {
		ns = "default"
	}
	cl.mu.Lock()
	if cl.auth != nil {
		cl.auth.cancel()
	}
	cl.restCfg, cl.httpClient, cl.host, cl.defaultNS, cl.dyn, cl.kube, cl.auth = cfg, httpClient, host, ns, dyn, kube, auth
	cl.mu.Unlock()

	// Obtain credentials first, bounded by the plugin timeout, so a browser
	// login does not count against the probe timeout.
	if auth != nil {
		if _, err := auth.getToken(cl.ctx); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(withOp(cl.ctx, "connect"), 15*time.Second)
	defer cancel()
	var ver struct {
		GitVersion string `json:"gitVersion"`
	}
	if err := cl.getJSON(ctx, "/version", nil, &ver); err != nil {
		return err
	}
	cl.mu.Lock()
	cl.version = ver.GitVersion
	cl.mu.Unlock()
	return nil
}

// do performs a request against the API server. Non-2xx responses become statusErr.
func (cl *cluster) do(ctx context.Context, method, path string, query url.Values, accept string, body io.Reader) (*http.Response, error) {
	cl.mu.Lock()
	client, host := cl.httpClient, cl.host
	cl.mu.Unlock()
	if client == nil {
		return nil, &api.Error{Kind: api.ErrUnreachable, Message: "not connected"}
	}
	u := host + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		return nil, responseError(resp)
	}
	return resp, nil
}

func (cl *cluster) getJSON(ctx context.Context, path string, query url.Values, out any) error {
	resp, err := cl.do(ctx, http.MethodGet, path, query, "application/json", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// resourcePath returns the URL path for a resource collection.
func resourcePath(gvr api.GVR, namespace string) string {
	var p string
	if gvr.Group == "" {
		p = "/api/" + gvr.Version
	} else {
		p = "/apis/" + gvr.Group + "/" + gvr.Version
	}
	if namespace != "" {
		p += "/namespaces/" + url.PathEscape(namespace)
	}
	return p + "/" + gvr.Resource
}

// ---- discovery ----

func (cl *cluster) discoveryCachePath() string {
	cl.mu.Lock()
	host := cl.host
	cl.mu.Unlock()
	sum := sha256.Sum256([]byte(cl.name + "\x00" + host))
	return filepath.Join(cl.c.opts.CacheDir, "discovery", hex.EncodeToString(sum[:8])+".json")
}

// loadDiscovery serves the cached discovery result, fetches a fresh one, runs
// the permission review, and starts the watchers that refresh discovery.
//
// A CRD or APIService created after a discovery fetch but before the
// watchers' first list produces no watch event, so discovery must be fetched
// after those lists. With a cached result on screen, core lists first and
// fetches discovery once. Without one, views wait on discovery, so core
// fetches it at once and again after the lists.
func (cl *cluster) loadDiscovery() {
	cached := false
	if raw, err := os.ReadFile(cl.discoveryCachePath()); err == nil {
		var res []api.ResourceKind
		if json.Unmarshal(raw, &res) == nil && len(res) > 0 {
			cl.setResources(res, true)
			cached = true
		}
	}
	gvrs := []api.GVR{gvrCRDs, gvrAPIServices}
	starts := make([]discoveryStart, len(gvrs))
	var wg sync.WaitGroup
	for i, gvr := range gvrs {
		wg.Go(func() {
			if i == 0 {
				if d := time.Duration(crdListDelay.Load()); d > 0 && !sleepCtx(cl.ctx, d) {
					return
				}
			}
			starts[i].rv, starts[i].err = cl.listForDiscovery(gvr)
		})
	}
	if !cached {
		cl.refreshDiscovery()
		cl.refreshRBAC()
	}
	wg.Wait()
	if cl.ctx.Err() != nil {
		return
	}
	cl.refreshDiscovery()
	if cached {
		cl.refreshRBAC()
	}
	for i, gvr := range gvrs {
		go cl.watchForDiscovery(gvr, i == 0, starts[i])
	}
}

// discoveryStart is the result of a discovery watcher's first list.
type discoveryStart struct {
	rv  string
	err error
}

// discoveryWriteDelay delays a discovery refresh before it stores its result. Tests set it to
// close a Core while a refresh is in progress.
var discoveryWriteDelay atomic.Int64

func (cl *cluster) refreshDiscovery() {
	cl.discoveryMu.Lock()
	defer cl.discoveryMu.Unlock()
	// Refreshes start from watch events, metrics polls, and timers; one can start after shutdown.
	if cl.ctx.Err() != nil {
		return
	}
	cl.mu.Lock()
	cfg, client := cl.restCfg, cl.httpClient
	cl.mu.Unlock()
	// The discovery client takes no context, so its requests are labelled by a transport.
	dclient := *client
	dclient.Transport = opTransport{op: "discovery", next: client.Transport}
	dc, err := discovery.NewDiscoveryClientForConfigAndClient(cfg, &dclient)
	if err != nil {
		return
	}
	lists, err := dc.ServerPreferredResources()
	if err != nil && len(lists) == 0 {
		cl.c.log.Warn("discovery failed", "context", cl.name, "err", err)
		cl.mu.Lock()
		have := cl.resources != nil
		cl.mu.Unlock()
		if !have {
			// Without any discovery data, views cannot start. Report it on the cluster.
			cl.setBase(api.ClusterFailed, &api.Error{Kind: classify(err).Kind, Message: "discovery failed: " + err.Error()}, nil)
		}
		return
	}
	out := []api.ResourceKind{}
	for _, l := range lists {
		gv, perr := parseGroupVersion(l.GroupVersion)
		if perr != nil {
			continue
		}
		for _, r := range l.APIResources {
			if strings.Contains(r.Name, "/") || !slices.Contains(r.Verbs, "list") {
				continue
			}
			gvr := api.GVR{Group: gv[0], Version: gv[1], Resource: r.Name}
			out = append(out, api.ResourceKind{
				GVR: gvr, Kind: r.Kind, Namespaced: r.Namespaced,
				Verbs: slices.Clone(r.Verbs), ShortNames: slices.Clone(r.ShortNames),
				Listable: true, Curated: curatedFor(gvr) != nil,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GVR.String() < out[j].GVR.String() })
	if d := time.Duration(discoveryWriteDelay.Load()); d > 0 {
		time.Sleep(d)
	}
	// A refresh that outlived shutdown must not write into the cache directory any more.
	if cl.ctx.Err() != nil {
		return
	}
	cl.setResources(out, false)
	if raw, err := json.Marshal(out); err == nil {
		p := cl.discoveryCachePath()
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		tmp := p + ".tmp"
		if os.WriteFile(tmp, raw, 0o600) == nil {
			_ = os.Rename(tmp, p)
		}
	}
}

func parseGroupVersion(gv string) ([2]string, error) {
	if gv == "v1" {
		return [2]string{"", "v1"}, nil
	}
	g, v, ok := strings.Cut(gv, "/")
	if !ok {
		return [2]string{"", gv}, nil
	}
	return [2]string{g, v}, nil
}

func (cl *cluster) setResources(res []api.ResourceKind, stale bool) {
	cl.mu.Lock()
	first := cl.resources == nil
	_, hadMetrics := cl.podMetricsGVRLocked()
	// Keep RBAC results across refreshes.
	if cl.rbacDone {
		prev := map[api.GVR]bool{}
		for _, r := range cl.resources {
			prev[r.GVR] = r.Listable
		}
		for i := range res {
			if l, ok := prev[res[i].GVR]; ok {
				res[i].Listable = l
			}
		}
	}
	cl.resources = res
	cl.resStale = stale
	cl.resGen++
	cl.kindIndex = map[string]api.ResourceKind{}
	for _, r := range res {
		cl.kindIndex[r.GVR.Group+"/"+r.Kind] = r
	}
	_, hasMetrics := cl.podMetricsGVRLocked()
	cl.notifyLocked()
	cl.mu.Unlock()
	if hasMetrics != hadMetrics && !first {
		cl.podMetricsChanged(hasMetrics)
	}
	cl.c.publish(api.Event{Type: api.EvResources, Resources: &api.ResourcesChanged{Context: cl.name, Resources: res, Stale: stale}})
	cl.c.clusterStateChanged(cl)
}

func (cl *cluster) refreshRBAC() {
	cl.mu.Lock()
	kube, ns := cl.kube, cl.defaultNS
	cl.mu.Unlock()
	if kube == nil {
		return
	}
	ctx, cancel := context.WithTimeout(withOp(cl.ctx, "rbac"), 15*time.Second)
	defer cancel()
	review, err := kube.AuthorizationV1().SelfSubjectRulesReviews().Create(ctx, &authv1.SelfSubjectRulesReview{Spec: authv1.SelfSubjectRulesReviewSpec{Namespace: ns}}, metav1.CreateOptions{})
	if err != nil {
		cl.c.log.Info("rbac review failed", "context", cl.name, "err", err)
		return
	}
	cl.mu.Lock()
	res := slices.Clone(cl.resources)
	for i := range res {
		res[i].Listable = rulesAllowList(review.Status.ResourceRules, res[i].GVR) || review.Status.Incomplete
	}
	cl.rbacDone = true
	cl.mu.Unlock()
	cl.mu.Lock()
	stale := cl.resStale
	cl.mu.Unlock()
	cl.setResources(res, stale)
}

func rulesAllowList(rules []authv1.ResourceRule, gvr api.GVR) bool {
	for _, r := range rules {
		if !(slices.Contains(r.Verbs, "list") || slices.Contains(r.Verbs, "*")) {
			continue
		}
		if !(slices.Contains(r.APIGroups, gvr.Group) || slices.Contains(r.APIGroups, "*")) {
			continue
		}
		if slices.Contains(r.Resources, gvr.Resource) || slices.Contains(r.Resources, "*") {
			return true
		}
	}
	return false
}

// crdListDelay delays the first CRD list. Tests set it to widen the gap between the first discovery
// fetch and the CRD list, where a created CRD is in neither. It holds nanoseconds and is atomic
// because a test resets it while clusters of earlier tests may still be starting their watchers.
var crdListDelay atomic.Int64

var (
	gvrCRDs        = api.GVR{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	gvrAPIServices = api.GVR{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"}
)

// watchForDiscovery refreshes discovery when objects of gvr change:
// CustomResourceDefinitions, and APIServices, which register aggregated APIs
// such as metrics-server's. It starts from the first list that loadDiscovery
// made, watches from its resourceVersion, and resumes each watch from the
// last version it saw. It lists and refreshes again only when the server
// reports that version expired, or after an error. The primary watcher, for
// CRDs, also refreshes discovery every 5 minutes when the user may not list
// its objects; one watcher doing so is enough.
func (cl *cluster) watchForDiscovery(gvr api.GVR, primary bool, start discoveryStart) {
	path := resourcePath(gvr, "")
	ctx := withOp(cl.ctx, "discovery watch "+gvr.Resource)
	first := true
	for {
		if cl.ctx.Err() != nil {
			return
		}
		rv, err := start.rv, start.err
		if !first {
			rv, err = cl.listForDiscovery(gvr)
		}
		first = false
		if err != nil {
			wait := 30 * time.Second
			if httpCode(err) == http.StatusForbidden {
				wait = 5 * time.Minute
			}
			select {
			case <-cl.ctx.Done():
				return
			case <-time.After(wait):
			}
			if httpCode(err) == http.StatusForbidden && primary {
				cl.refreshDiscovery()
			}
			continue
		}
		if start.rv != rv {
			// A list after the first: objects may have changed since the last refresh.
			cl.refreshDiscovery()
		}
		for cl.ctx.Err() == nil {
			next, expired := cl.watchForDiscoveryFrom(ctx, path, rv)
			if expired {
				break
			}
			if next == rv {
				// The watch ended without progress, for example after a connection error.
				if !sleepCtx(cl.ctx, 5*time.Second) {
					return
				}
			}
			rv = next
		}
		start = discoveryStart{}
	}
}

// listForDiscovery lists one object of gvr and returns the list's resourceVersion.
func (cl *cluster) listForDiscovery(gvr api.GVR) (string, error) {
	ctx, cancel := context.WithTimeout(withOp(cl.ctx, "discovery watch "+gvr.Resource), 30*time.Second)
	defer cancel()
	accept := "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1,application/json"
	resp, err := cl.do(ctx, http.MethodGet, resourcePath(gvr, ""), url.Values{"limit": {"1"}}, accept, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var list struct {
		Metadata metav1.ListMeta `json:"metadata"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return "", err
	}
	return list.Metadata.ResourceVersion, nil
}

// watchForDiscoveryFrom watches from rv until the watch ends. It returns the last resourceVersion
// it saw, and whether the server reported rv as expired.
func (cl *cluster) watchForDiscoveryFrom(ctx context.Context, path, rv string) (string, bool) {
	q := url.Values{"watch": {"1"}, "resourceVersion": {rv}, "allowWatchBookmarks": {"true"}, "timeoutSeconds": {"600"}}
	resp, err := cl.do(ctx, http.MethodGet, path, q, "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1,application/json", nil)
	if err != nil {
		return rv, httpCode(err) == http.StatusGone
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	var timer *time.Timer
	for {
		var ev struct {
			Type   string `json:"type"`
			Object struct {
				Code     int `json:"code"`
				Metadata struct {
					ResourceVersion string `json:"resourceVersion"`
				} `json:"metadata"`
			} `json:"object"`
		}
		if err := dec.Decode(&ev); err != nil {
			return rv, false
		}
		switch ev.Type {
		case "ADDED", "MODIFIED", "DELETED":
			if timer != nil {
				timer.Stop()
			}
			timer = time.AfterFunc(time.Second, cl.refreshDiscovery)
		case "ERROR":
			return rv, ev.Object.Code == http.StatusGone
		}
		if v := ev.Object.Metadata.ResourceVersion; v != "" {
			rv = v
		}
	}
}

// waitResources waits for discovery data. It fails if the cluster is Failed before any data arrives.
func (cl *cluster) waitResources(ctx context.Context) ([]api.ResourceKind, error) {
	for {
		cl.mu.Lock()
		res := cl.resources
		st, err := cl.stateLocked()
		ch := cl.changed
		cl.mu.Unlock()
		if res != nil {
			return res, nil
		}
		if st == api.ClusterFailed && err != nil {
			return nil, err
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// resolve finds a resource kind by GVR, or by resource name, kind, or short name when version is empty.
func (cl *cluster) resolve(gvr api.GVR) (api.ResourceKind, bool) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	for _, r := range cl.resources {
		if r.GVR == gvr {
			return r, true
		}
	}
	if gvr.Version == "" {
		name := strings.ToLower(gvr.Resource)
		var best *api.ResourceKind
		for i, r := range cl.resources {
			if gvr.Group != "" && r.GVR.Group != gvr.Group {
				continue
			}
			if r.GVR.Resource == name || strings.ToLower(r.Kind) == name || slices.Contains(r.ShortNames, name) {
				if best == nil || resolveRank(r) < resolveRank(*best) {
					best = &cl.resources[i]
				}
			}
		}
		if best != nil {
			return *best, true
		}
	}
	return api.ResourceKind{}, false
}

// resolveRank orders ambiguous matches: the core group first, then other
// groups, then aggregated metrics resources that shadow core names.
func resolveRank(r api.ResourceKind) int {
	switch {
	case r.GVR.Group == "":
		return 0
	case strings.HasPrefix(r.GVR.Group, "metrics.k8s.io"):
		return 2
	}
	return 1
}

// kindToGVR maps an apiVersion and kind, as in an owner reference, to a resource.
func (cl *cluster) kindToGVR(apiVersion, kind string) (api.GVR, bool) {
	gv, _ := parseGroupVersion(apiVersion)
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if r, ok := cl.kindIndex[gv[0]+"/"+kind]; ok {
		return r.GVR, true
	}
	if g, ok := wellKnownKinds[kind]; ok && g.Group == gv[0] {
		return g, true
	}
	return api.GVR{}, false
}

var wellKnownKinds = map[string]api.GVR{
	"Pod":         {Version: "v1", Resource: "pods"},
	"Node":        {Version: "v1", Resource: "nodes"},
	"ReplicaSet":  {Group: "apps", Version: "v1", Resource: "replicasets"},
	"Deployment":  {Group: "apps", Version: "v1", Resource: "deployments"},
	"StatefulSet": {Group: "apps", Version: "v1", Resource: "statefulsets"},
	"DaemonSet":   {Group: "apps", Version: "v1", Resource: "daemonsets"},
	"Job":         {Group: "batch", Version: "v1", Resource: "jobs"},
	"CronJob":     {Group: "batch", Version: "v1", Resource: "cronjobs"},
}

func (cl *cluster) clients() (dynamic.Interface, kubernetes.Interface, error) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if cl.dyn == nil {
		return nil, nil, &api.Error{Kind: api.ErrUnreachable, Message: fmt.Sprintf("context %s is not connected", cl.name)}
	}
	return cl.dyn, cl.kube, nil
}

// waitReady waits until the cluster finished its first connection.
func (cl *cluster) waitReady(ctx context.Context) error {
	for {
		cl.mu.Lock()
		base, err := cl.base, cl.baseErr
		ch := cl.changed
		cl.mu.Unlock()
		if base == api.ClusterReady {
			return nil
		}
		if base == api.ClusterFailed && err != nil {
			return err
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ---- sources registry ----

func (cl *cluster) acquireSource(key sourceKey, kind api.ResourceKind) *source {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	s := cl.sources[key]
	if s == nil {
		s = newSource(cl, key, kind)
		cl.sources[key] = s
		s.refs++
		go s.run()
		return s
	}
	s.acquire()
	return s
}

// syncedSource reports whether a source for key runs and has completed its first list.
func (cl *cluster) syncedSource(key sourceKey) bool {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	s := cl.sources[key]
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.synced && !s.retired
}

// releaseSource drops one reference. The source stops after the grace period
// unless it is acquired again. Lock order: cl.mu before s.mu.
func (cl *cluster) releaseSource(s *source) {
	s.mu.Lock()
	s.refs--
	if s.refs <= 0 && s.stopTimer == nil {
		s.stopTimer = time.AfterFunc(cl.c.opts.GracePeriod, func() { cl.maybeStopSource(s) })
	}
	s.mu.Unlock()
}

func (cl *cluster) maybeStopSource(s *source) {
	cl.mu.Lock()
	s.mu.Lock()
	if s.refs > 0 {
		s.mu.Unlock()
		cl.mu.Unlock()
		return
	}
	s.stopTimer = nil
	if cl.sources[s.key] == s {
		delete(cl.sources, s.key)
	}
	s.mu.Unlock()
	cl.mu.Unlock()
	s.stop()
	cl.dropSourceHealth(s)
}
