// Package core owns cluster connections, caches, row models, and actions for
// luns. It has no knowledge of any frontend. Frontends call the methods on
// Core and receive api.Event values from Subscribe.
package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NovelAI/luns/core/api"
)

// Options configures a Core.
type Options struct {
	// ConfigPath is the luns config file. Default: ~/.config/luns/config.yaml.
	ConfigPath string
	// CacheDir holds the discovery cache and log spill files. Default: the OS user cache dir + /luns.
	CacheDir string
	// Kubeconfigs overrides the kubeconfig search ($KUBECONFIG, else ~/.kube/config).
	Kubeconfigs []string
	// Env is the environment for exec plugins. Default: os.Environ().
	Env    []string
	Logger *slog.Logger
	// GracePeriod is how long sources stay alive after their last view closes. Default: 5m.
	GracePeriod time.Duration
	// AuthWaitDelay is how long an exec plugin runs before the cluster enters AuthWaiting. Default: 1.5s.
	AuthWaitDelay time.Duration
	// AuthTimeout and InteractiveAuthTimeout bound exec plugin runs. Defaults: 30s and 180s.
	AuthTimeout            time.Duration
	InteractiveAuthTimeout time.Duration
	// ViewCoalesce is the minimum interval between ViewChanged events per view. Default: 100ms.
	ViewCoalesce time.Duration
	// PageSize is the LIST page size. Default: 5000, so most lists take one
	// request; each page costs a round trip, which is what makes paging slow
	// over high-latency connections.
	PageSize int
	// RetryBase and RetryMax bound reconnect backoff. Defaults: 1s and 60s.
	RetryBase time.Duration
	RetryMax  time.Duration
	// LogTailLines is the initial log tail. Default: 1000.
	LogTailLines int
	// PodMetricsInterval is how often the CPU and MEM columns of Pods views refresh. Default: 30s.
	PodMetricsInterval time.Duration
	// DiskWarnBytes triggers a log disk-space warning. Default: 1 GiB.
	DiskWarnBytes uint64
	// DisableProtobuf lists and watches built-in kinds in JSON instead of
	// protobuf. It exists to compare the two.
	DisableProtobuf bool
	// LogHistoryDelay delays the background history load of workload logs.
	// Tests against real clusters use it to see followed lines arrive first.
	LogHistoryDelay time.Duration
}

func (o *Options) setDefaults() error {
	home, _ := os.UserHomeDir()
	if o.ConfigPath == "" {
		o.ConfigPath = filepath.Join(home, ".config", "luns", "config.yaml")
	}
	if o.CacheDir == "" {
		d, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("no cache dir: %w", err)
		}
		o.CacheDir = filepath.Join(d, "luns")
	}
	if o.Env == nil {
		o.Env = os.Environ()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	if o.GracePeriod == 0 {
		o.GracePeriod = 5 * time.Minute
	}
	if o.AuthWaitDelay == 0 {
		o.AuthWaitDelay = 1500 * time.Millisecond
	}
	if o.AuthTimeout == 0 {
		o.AuthTimeout = 30 * time.Second
	}
	if o.InteractiveAuthTimeout == 0 {
		o.InteractiveAuthTimeout = 180 * time.Second
	}
	if o.ViewCoalesce == 0 {
		o.ViewCoalesce = 100 * time.Millisecond
	}
	if o.PageSize == 0 {
		o.PageSize = 5000
	}
	if o.RetryBase == 0 {
		o.RetryBase = time.Second
	}
	if o.RetryMax == 0 {
		o.RetryMax = 60 * time.Second
	}
	if o.LogTailLines == 0 {
		o.LogTailLines = 1000
	}
	if o.PodMetricsInterval == 0 {
		o.PodMetricsInterval = 30 * time.Second
	}
	if o.DiskWarnBytes == 0 {
		o.DiskWarnBytes = 1 << 30
	}
	return os.MkdirAll(o.CacheDir, 0o700)
}

// Core is the luns backend. All methods are safe for concurrent use.
type Core struct {
	// seq numbers view statuses, log statuses, and detail events in the order they are computed.
	seq  atomic.Uint64
	opts Options
	log  *slog.Logger
	bus  *bus
	ctx  context.Context
	stop context.CancelFunc

	cfg  *configStore
	kube *kubeconfigStore
	reqs *requestLog

	idSeq atomic.Uint64

	mu       sync.Mutex
	clusters map[string]*cluster
	views    map[api.ViewID]*view
	details  map[api.DetailID]*detail
	logs     map[api.LogID]*logStream
	execs    map[api.ExecID]*execSession
	pfs      map[api.PortForwardID]*portForward
	drains   map[api.DrainID]*drain
	// shorts is the short name of each context as last published, to detect changes.
	shorts map[string]string
}

// New creates a Core. It loads the luns config and kubeconfig files and starts watching them.
func New(opts Options) (*Core, error) {
	if err := opts.setDefaults(); err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	c := &Core{
		opts:     opts,
		log:      opts.Logger,
		bus:      newBus(),
		ctx:      ctx,
		stop:     stop,
		clusters: map[string]*cluster{},
		views:    map[api.ViewID]*view{},
		details:  map[api.DetailID]*detail{},
		logs:     map[api.LogID]*logStream{},
		execs:    map[api.ExecID]*execSession{},
		pfs:      map[api.PortForwardID]*portForward{},
		drains:   map[api.DrainID]*drain{},
	}
	c.reqs = newRequestLog(c)
	c.cfg = newConfigStore(c, opts.ConfigPath)
	c.kube = newKubeconfigStore(c)
	if err := c.cfg.start(); err != nil {
		stop()
		return nil, err
	}
	if err := c.kube.start(); err != nil {
		stop()
		return nil, err
	}
	return c, nil
}

// Close stops all connections, streams, and watchers.
func (c *Core) Close() {
	c.stop()
	c.mu.Lock()
	clusters := make([]*cluster, 0, len(c.clusters))
	for _, cl := range c.clusters {
		clusters = append(clusters, cl)
	}
	pfs := make([]*portForward, 0, len(c.pfs))
	for _, pf := range c.pfs {
		pfs = append(pfs, pf)
	}
	logs := make([]*logStream, 0, len(c.logs))
	for _, l := range c.logs {
		logs = append(logs, l)
	}
	c.mu.Unlock()
	for _, pf := range pfs {
		pf.close()
	}
	for _, l := range logs {
		l.close()
	}
	for _, cl := range clusters {
		cl.shutdown()
	}
}

// Subscribe returns a channel of events and a function that ends the subscription.
// The first event is the current context list.
func (c *Core) Subscribe() (<-chan api.Event, func()) {
	ch, cancel := c.bus.subscribe()
	return ch, cancel
}

func (c *Core) publish(ev api.Event) { c.bus.publish(ev) }

func (c *Core) newID(prefix string) string {
	return fmt.Sprintf("%s%d", prefix, c.idSeq.Add(1))
}

// Contexts lists kubeconfig contexts with their connection state, sorted by name.
func (c *Core) Contexts() []api.ContextInfo {
	shorts := c.shortNames()
	out := make([]api.ContextInfo, 0, len(shorts))
	for n, s := range shorts {
		out = append(out, c.contextInfoShort(n, s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (c *Core) contextInfo(name string) api.ContextInfo {
	return c.contextInfoShort(name, c.shortNames()[name])
}

func (c *Core) contextInfoShort(name, short string) api.ContextInfo {
	info := c.kube.describe(name)
	info.Short = short
	c.mu.Lock()
	cl := c.clusters[name]
	c.mu.Unlock()
	if cl == nil {
		info.State = api.ClusterIdle
		return info
	}
	cl.fillInfo(&info)
	return info
}

// Connect starts connecting to a context. It returns immediately; progress arrives as context events.
func (c *Core) Connect(name string) error {
	_, err := c.cluster(name)
	return err
}

// cluster returns the cluster for a context, connecting it if needed.
func (c *Core) cluster(name string) (*cluster, error) {
	if !c.kube.has(name) {
		return nil, &api.Error{Kind: api.ErrNotFound, Message: fmt.Sprintf("context %q not found in kubeconfig", name)}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return nil, errors.New("core is closed")
	}
	cl := c.clusters[name]
	if cl == nil {
		cl = newCluster(c, name)
		c.clusters[name] = cl
		cl.start()
	}
	return cl, nil
}

func (c *Core) existingCluster(name string) *cluster {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clusters[name]
}

// ConnectAll connects every context.
func (c *Core) ConnectAll() {
	for _, n := range c.kube.contextNames() {
		_ = c.Connect(n)
	}
}

// Disconnect stops a context's connection and all of its sources.
// Views on the context stay open and report the Idle cluster as Failed.
func (c *Core) Disconnect(name string) {
	c.mu.Lock()
	cl := c.clusters[name]
	delete(c.clusters, name)
	c.mu.Unlock()
	if cl != nil {
		cl.shutdown()
	}
	info := c.contextInfo(name)
	c.publish(api.Event{Type: api.EvContext, Context: &info})
	c.mu.Lock()
	views := make([]*view, 0)
	for _, v := range c.views {
		if v.context == name {
			views = append(views, v)
		}
	}
	c.mu.Unlock()
	for _, v := range views {
		v.clusterGone()
	}
}

// RetryNow skips the backoff wait of a failed context.
func (c *Core) RetryNow(name string) {
	if cl := c.existingCluster(name); cl != nil {
		cl.retryNow()
	}
}

// CancelAuth kills a running exec plugin for a context, such as a browser login.
func (c *Core) CancelAuth(name string) {
	if cl := c.existingCluster(name); cl != nil {
		cl.cancelAuth()
	}
}

// Resources returns the discovered resource kinds of a context. It connects the context if needed
// and waits until discovery data is available or ctx ends.
func (c *Core) Resources(ctx context.Context, name string) ([]api.ResourceKind, error) {
	cl, err := c.cluster(name)
	if err != nil {
		return nil, err
	}
	return cl.waitResources(ctx)
}

// nextSeq returns the next sequence number for a status or event.
func (c *Core) nextSeq() uint64 { return c.seq.Add(1) }
