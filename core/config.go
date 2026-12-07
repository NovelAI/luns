package core

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.yaml.in/yaml/v3"

	"github.com/NovelAI/luns/core/api"
)

// configStore owns the luns config file. It keeps the last valid config when
// the file fails to parse, and preserves comments when writing.
type configStore struct {
	c    *Core
	path string

	mu      sync.Mutex
	cfg     api.Config
	err     *api.Error
	lastRaw []byte
}

func newConfigStore(c *Core, path string) *configStore {
	return &configStore{c: c, path: path}
}

func (s *configStore) start() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	s.reload(false)
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	// Watch the directory: editors and atomic writes replace the file, which drops a file watch.
	if err := w.Add(filepath.Dir(s.path)); err != nil {
		w.Close()
		return err
	}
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
				if filepath.Clean(ev.Name) != filepath.Clean(s.path) {
					continue
				}
				if timer != nil {
					timer.Stop()
				}
				timer = time.AfterFunc(50*time.Millisecond, func() { s.reload(true) })
			case err, ok := <-w.Errors:
				if !ok {
					return
				}
				s.c.log.Warn("config watcher", "err", err)
			}
		}
	}()
	return nil
}

func (s *configStore) reload(publish bool) {
	raw, err := os.ReadFile(s.path)
	s.mu.Lock()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.cfg = api.Config{}
		s.err = nil
		s.lastRaw = nil
	case err != nil:
		s.err = &api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("reading %s: %v", s.path, err)}
	case bytes.Equal(raw, s.lastRaw) && s.err == nil:
		s.mu.Unlock()
		return
	default:
		var cfg api.Config
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			// Keep the last valid config and report the parse error.
			s.err = &api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("parsing %s: %v", s.path, err)}
		} else if verr := validateConfig(&cfg); verr != nil {
			s.err = &api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("invalid %s: %v", s.path, verr)}
		} else {
			s.cfg = cfg
			s.err = nil
		}
		s.lastRaw = raw
	}
	st := s.statusLocked()
	s.mu.Unlock()
	if publish {
		s.c.publish(api.Event{Type: api.EvConfig, Config: &st})
		s.c.configChanged()
	}
}

func validateConfig(cfg *api.Config) error {
	for i, r := range cfg.Highlight {
		if r.Context == "" {
			return fmt.Errorf("highlight[%d]: context is required (use \"*\" for all)", i)
		}
		if _, err := path.Match(r.Context, ""); err != nil {
			return fmt.Errorf("highlight[%d]: bad context glob %q: %v", i, r.Context, err)
		}
	}
	owner := map[string]string{}
	for _, ctx := range slices.Sorted(maps.Keys(cfg.Aliases)) {
		a := cfg.Aliases[ctx]
		if ctx == "" || a == "" {
			return fmt.Errorf("aliases: context %q: context and alias must not be empty", ctx)
		}
		if other, dup := owner[a]; dup {
			return fmt.Errorf("aliases: %q is the alias of both %q and %q", a, other, ctx)
		}
		owner[a] = ctx
	}
	return nil
}

func (s *configStore) statusLocked() api.ConfigStatus {
	return api.ConfigStatus{Config: cloneConfig(s.cfg), Path: s.path, Error: s.err}
}

func (s *configStore) status() api.ConfigStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *configStore) get() api.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneConfig(s.cfg)
}

func cloneConfig(c api.Config) api.Config {
	out := c
	out.Kubeconfigs = slices.Clone(c.Kubeconfigs)
	out.Highlight = make([]api.HighlightRule, len(c.Highlight))
	for i, r := range c.Highlight {
		r.Namespaces = slices.Clone(r.Namespaces)
		out.Highlight[i] = r
	}
	out.Aliases = maps.Clone(c.Aliases)
	if c.AccessibleNamespaces != nil {
		out.AccessibleNamespaces = map[string][]string{}
		for k, v := range c.AccessibleNamespaces {
			out.AccessibleNamespaces[k] = slices.Clone(v)
		}
	}
	return out
}

// write replaces the config file with cfg. Top-level keys present in the
// existing file keep their comments; the write is atomic.
func (s *configStore) write(cfg api.Config) error {
	if err := validateConfig(&cfg); err != nil {
		return &api.Error{Kind: api.ErrInvalid, Message: err.Error()}
	}
	var newDoc yaml.Node
	if err := newDoc.Encode(cfg); err != nil {
		return err
	}
	out := &newDoc
	if raw, err := os.ReadFile(s.path); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var old yaml.Node
		if yaml.Unmarshal(raw, &old) == nil && len(old.Content) == 1 && old.Content[0].Kind == yaml.MappingNode {
			mergeMapping(old.Content[0], &newDoc)
			out = old.Content[0]
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(out); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".config-*.yaml")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	s.reload(true)
	return nil
}

// mergeMapping updates old in place so its keys and values match newMap,
// keeping comments attached to keys that already exist.
func mergeMapping(old, newMap *yaml.Node) {
	newVals := map[string]*yaml.Node{}
	var order []string
	for i := 0; i+1 < len(newMap.Content); i += 2 {
		k := newMap.Content[i].Value
		newVals[k] = newMap.Content[i+1]
		order = append(order, k)
	}
	var content []*yaml.Node
	seen := map[string]bool{}
	for i := 0; i+1 < len(old.Content); i += 2 {
		k := old.Content[i]
		nv, ok := newVals[k.Value]
		if !ok {
			continue
		}
		seen[k.Value] = true
		ov := old.Content[i+1]
		nv.HeadComment = ov.HeadComment
		nv.LineComment = ov.LineComment
		nv.FootComment = ov.FootComment
		content = append(content, k, nv)
	}
	for _, k := range order {
		if seen[k] {
			continue
		}
		content = append(content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}, newVals[k])
	}
	old.Content = content
}

// Config returns the current config and any parse error.
func (c *Core) Config() api.ConfigStatus { return c.cfg.status() }

// SetConfig replaces the config file contents. Comments on existing top-level keys survive.
func (c *Core) SetConfig(cfg api.Config) error { return c.cfg.write(cfg) }

// configChanged reapplies config to running state.
func (c *Core) configChanged() {
	c.kube.reload()
	shorts := c.shortNames()
	c.mu.Lock()
	shortsChanged := !maps.Equal(shorts, c.shorts)
	c.shorts = shorts
	c.mu.Unlock()
	if shortsChanged {
		c.publish(api.Event{Type: api.EvContexts, Contexts: c.Contexts()})
	}
	c.mu.Lock()
	views := make([]*view, 0, len(c.views))
	for _, v := range c.views {
		views = append(views, v)
	}
	c.mu.Unlock()
	for _, v := range views {
		v.configChanged()
	}
}

// highlightFor returns the first highlight rule matching a context and namespace.
// Rules without namespaces match the whole cluster, including cluster-scoped objects.
func (c *Core) highlightFor(context, namespace string) *api.Highlight {
	cfg := c.cfg.get()
	return matchHighlight(cfg.Highlight, context, namespace)
}

func matchHighlight(rules []api.HighlightRule, context, namespace string) *api.Highlight {
	for _, r := range rules {
		if ok, _ := path.Match(r.Context, context); !ok {
			continue
		}
		if len(r.Namespaces) == 0 || (namespace != "" && slices.Contains(r.Namespaces, namespace)) {
			return &api.Highlight{Color: r.Color, Protected: r.Protected}
		}
	}
	return nil
}

// protectedConfirmation returns the text the user must type to act on a
// protected target, or "" when the target is not protected.
func (c *Core) protectedConfirmation(context, namespace string) string {
	cfg := c.cfg.get()
	for _, r := range cfg.Highlight {
		if ok, _ := path.Match(r.Context, context); !ok || !r.Protected {
			continue
		}
		if len(r.Namespaces) == 0 {
			return context
		}
		if namespace != "" && slices.Contains(r.Namespaces, namespace) {
			return namespace
		}
	}
	return ""
}

func (c *Core) checkProtected(context, namespace, confirm string) error {
	want := c.protectedConfirmation(context, namespace)
	if want == "" || confirm == want {
		return nil
	}
	target := "namespace " + namespace
	if want == context {
		target = "context " + context
	}
	return &api.Error{Kind: api.ErrProtected, Message: fmt.Sprintf("%s is protected: type %q to confirm", target, want), Detail: want}
}
