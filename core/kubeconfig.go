package core

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/NovelAI/luns/core/api"
)

// kubeconfigStore reads the user's real kubeconfig files and reloads them on change.
// luns never copies or writes kubeconfig files.
type kubeconfigStore struct {
	c *Core

	mu      sync.Mutex
	paths   []string
	raw     *clientcmdapi.Config
	loadErr error
	watcher *fsnotify.Watcher
	watched map[string]bool
}

func newKubeconfigStore(c *Core) *kubeconfigStore {
	return &kubeconfigStore{c: c, watched: map[string]bool{}}
}

func (s *kubeconfigStore) searchPaths() []string {
	var paths []string
	if len(s.c.opts.Kubeconfigs) > 0 {
		paths = slices.Clone(s.c.opts.Kubeconfigs)
	} else if env := os.Getenv("KUBECONFIG"); env != "" {
		paths = filepath.SplitList(env)
	} else {
		home, _ := os.UserHomeDir()
		paths = []string{filepath.Join(home, ".kube", "config")}
	}
	for _, p := range s.c.cfg.get().Kubeconfigs {
		if strings.HasPrefix(p, "~/") {
			home, _ := os.UserHomeDir()
			p = filepath.Join(home, p[2:])
		}
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	return paths
}

func (s *kubeconfigStore) start() error {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	s.watcher = w
	s.reload()
	go func() {
		defer w.Close()
		var timer *time.Timer
		for {
			select {
			case <-s.c.ctx.Done():
				return
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				s.mu.Lock()
				relevant := slices.Contains(s.paths, filepath.Clean(ev.Name))
				s.mu.Unlock()
				if !relevant {
					continue
				}
				if timer != nil {
					timer.Stop()
				}
				timer = time.AfterFunc(100*time.Millisecond, s.reload)
			case <-w.Errors:
			}
		}
	}()
	return nil
}

func (s *kubeconfigStore) reload() {
	paths := s.searchPaths()
	for i := range paths {
		paths[i] = filepath.Clean(paths[i])
	}
	rules := &clientcmd.ClientConfigLoadingRules{Precedence: paths}
	raw, err := rules.Load()
	s.mu.Lock()
	changed := s.raw == nil || err != nil || !sameContexts(s.raw, raw)
	s.paths = paths
	if err == nil {
		s.raw = raw
	}
	s.loadErr = err
	if s.watcher != nil {
		for _, p := range paths {
			dir := filepath.Dir(p)
			if !s.watched[dir] {
				if s.watcher.Add(dir) == nil {
					s.watched[dir] = true
				}
			}
		}
	}
	s.mu.Unlock()
	if err != nil {
		s.c.publish(api.Event{Type: api.EvNotice, Notice: &api.Notice{Level: "error", Message: "failed to load kubeconfig", Detail: err.Error()}})
	}
	if changed {
		s.c.publish(api.Event{Type: api.EvContexts, Contexts: s.c.Contexts()})
	}
}

func sameContexts(a, b *clientcmdapi.Config) bool {
	if a == nil || b == nil || len(a.Contexts) != len(b.Contexts) {
		return false
	}
	for n := range a.Contexts {
		if _, ok := b.Contexts[n]; !ok {
			return false
		}
	}
	return true
}

func (s *kubeconfigStore) contextNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.raw == nil {
		return nil
	}
	names := make([]string, 0, len(s.raw.Contexts))
	for n := range s.raw.Contexts {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (s *kubeconfigStore) has(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.raw == nil {
		return false
	}
	_, ok := s.raw.Contexts[name]
	return ok
}

func (s *kubeconfigStore) describe(name string) api.ContextInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := api.ContextInfo{Name: name}
	if s.raw == nil {
		return info
	}
	if ctx := s.raw.Contexts[name]; ctx != nil {
		info.Cluster = ctx.Cluster
		info.Namespace = ctx.Namespace
		if cl := s.raw.Clusters[ctx.Cluster]; cl != nil {
			info.Server = cl.Server
		}
	}
	return info
}

// restConfig builds a client config for a context. Exec credential plugins are
// removed from the returned config and returned separately, because core runs
// them itself.
func (s *kubeconfigStore) restConfig(name string) (*rest.Config, *clientcmdapi.ExecConfig, string, error) {
	s.mu.Lock()
	raw := s.raw
	s.mu.Unlock()
	if raw == nil {
		return nil, nil, "", &api.Error{Kind: api.ErrInternal, Message: "kubeconfig not loaded"}
	}
	cc := clientcmd.NewNonInteractiveClientConfig(*raw, name, &clientcmd.ConfigOverrides{}, nil)
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, nil, "", &api.Error{Kind: api.ErrInvalid, Message: "kubeconfig context " + name + ": " + err.Error()}
	}
	ns, _, _ := cc.Namespace()
	var execCfg *clientcmdapi.ExecConfig
	if cfg.ExecProvider != nil {
		execCfg = cfg.ExecProvider.DeepCopy()
		cfg.ExecProvider = nil
	}
	cfg.QPS = 50
	cfg.Burst = 100
	cfg.UserAgent = "luns"
	return cfg, execCfg, ns, nil
}
