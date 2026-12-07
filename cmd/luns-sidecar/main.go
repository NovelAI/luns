// luns-sidecar is the backend process of the luns GUI. Electron starts it with
// LUNS_TOKEN set, reads "LUNS_LISTENING <port>" from stdout, and connects to
// ws://127.0.0.1:<port>/ws. The sidecar exits when its stdin closes, so it
// cannot outlive a crashed Electron main process.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/shellenv"
	"github.com/NovelAI/luns/sidecar"
)

func main() {
	token := os.Getenv("LUNS_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "LUNS_TOKEN must be set")
		os.Exit(2)
	}
	var origins []string
	for o := range strings.SplitSeq(os.Getenv("LUNS_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			origins = append(origins, o)
		}
	}

	ring := newRing(500)
	handlers := []slog.Handler{ring}
	logPath := os.Getenv("LUNS_LOG_FILE")
	if logPath == "" {
		if d, err := os.UserCacheDir(); err == nil {
			logPath = filepath.Join(d, "luns", "sidecar.log")
		}
	}
	if logPath != "" {
		_ = os.MkdirAll(filepath.Dir(logPath), 0o700)
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			handlers = append(handlers, slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelInfo}))
		}
	}
	log := slog.New(multiHandler(handlers))

	configPath := os.Getenv("LUNS_CONFIG")
	if configPath == "" {
		configPath = core.DefaultConfigPath()
	}
	cfg, cfgErr := core.LoadConfigFile(configPath)
	if cfgErr != nil {
		log.Warn("config", "err", cfgErr)
	}
	env := os.Environ()
	shellErr := ""
	if (cfg.Env.LoadLoginShell == nil || *cfg.Env.LoadLoginShell) && os.Getenv("LUNS_SKIP_SHELL_ENV") == "" {
		start := time.Now()
		loaded, err := shellenv.Load(context.Background(), 10*time.Second)
		if err != nil {
			shellErr = err.Error()
			log.Warn("login shell environment", "err", err)
		} else {
			env = loaded
			log.Info("login shell environment loaded", "took", time.Since(start))
		}
	}

	opts := core.Options{ConfigPath: configPath, Env: env, Logger: log}
	// LUNS_TEST_LOG_HISTORY_DELAY lets GUI tests see a workload log's history arrive late.
	if d, err := time.ParseDuration(os.Getenv("LUNS_TEST_LOG_HISTORY_DELAY")); err == nil {
		opts.LogHistoryDelay = d
	}
	c, err := core.New(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "core:", err)
		os.Exit(1)
	}
	srv := sidecar.New(c, sidecar.Options{
		Token: token, Origins: origins, Logger: log, ShellEnvError: shellErr,
		Diagnostics: func() string {
			var b strings.Builder
			fmt.Fprintf(&b, "luns sidecar %s, %s %s/%s\n", sidecar.Version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
			fmt.Fprintf(&b, "config: %s\nlog: %s\n", configPath, logPath)
			if shellErr != "" {
				fmt.Fprintf(&b, "shell environment error: %s\n", shellErr)
			}
			b.WriteString("\ncontexts:\n")
			for _, ci := range c.Contexts() {
				fmt.Fprintf(&b, "  %s: %s %s", ci.Name, ci.State, ci.ServerVersion)
				if ci.Error != nil {
					fmt.Fprintf(&b, " error=%q", ci.Error.Error())
				}
				b.WriteString("\n")
			}
			b.WriteString("\nrecent log:\n")
			b.WriteString(ring.text())
			return b.String()
		},
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "listen:", err)
		os.Exit(1)
	}
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	fmt.Printf("LUNS_LISTENING %d\n", ln.Addr().(*net.TCPAddr).Port)

	done := make(chan struct{})
	var once sync.Once
	quit := func(reason string) {
		once.Do(func() {
			log.Info("exiting", "reason", reason)
			close(done)
		})
	}
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		quit("stdin closed")
	}()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() { quit((<-sigs).String()) }()
	<-done
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = hs.Shutdown(ctx)
	cancel()
	c.Close()
}

// ring keeps the last n log records for diagnostics.
type ring struct {
	mu    sync.Mutex
	lines []string
	n     int
	attrs []slog.Attr
}

func newRing(n int) *ring { return &ring{n: n} }

func (r *ring) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (r *ring) Handle(_ context.Context, rec slog.Record) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s", rec.Time.Format(time.RFC3339), rec.Level, rec.Message)
	rec.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&b, " %s=%v", a.Key, a.Value)
		return true
	})
	r.mu.Lock()
	r.lines = append(r.lines, b.String())
	if len(r.lines) > r.n {
		r.lines = r.lines[len(r.lines)-r.n:]
	}
	r.mu.Unlock()
	return nil
}

func (r *ring) WithAttrs(attrs []slog.Attr) slog.Handler { return r }
func (r *ring) WithGroup(string) slog.Handler            { return r }

func (r *ring) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

type multiHandler []slog.Handler

func (m multiHandler) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range m {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (m multiHandler) Handle(ctx context.Context, r slog.Record) error {
	for _, h := range m {
		if h.Enabled(ctx, r.Level) {
			_ = h.Handle(ctx, r.Clone())
		}
	}
	return nil
}

func (m multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(multiHandler, len(m))
	for i, h := range m {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (m multiHandler) WithGroup(name string) slog.Handler {
	out := make(multiHandler, len(m))
	for i, h := range m {
		out[i] = h.WithGroup(name)
	}
	return out
}
