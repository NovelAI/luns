package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/NovelAI/luns/core/api"
)

// execAuth runs a kubeconfig exec credential plugin. client-go's own runner has
// no timeout, discards stderr, and blocks every request to the cluster while a
// plugin waits on a browser login. execAuth runs one plugin process at a time
// per cluster, with a timeout, captured stderr, and an AuthWaiting signal.
type execAuth struct {
	cfg         *clientcmdapi.ExecConfig
	env         func() []string
	interactive bool
	timeout     time.Duration
	waitDelay   time.Duration
	onWaiting   func(msg string)
	onDone      func()

	mu      sync.Mutex
	token   string
	expiry  time.Time
	running *execRun
}

type execRun struct {
	done   chan struct{}
	token  string
	expiry time.Time
	err    error
	cancel func()
}

func newExecAuth(cfg *clientcmdapi.ExecConfig, env func() []string, opts *Options, onWaiting func(string), onDone func()) *execAuth {
	a := &execAuth{cfg: cfg, env: env, onWaiting: onWaiting, onDone: onDone, waitDelay: opts.AuthWaitDelay}
	a.interactive = isInteractivePlugin(cfg)
	if a.interactive {
		a.timeout = opts.InteractiveAuthTimeout
	} else {
		a.timeout = opts.AuthTimeout
	}
	return a
}

func isInteractivePlugin(cfg *clientcmdapi.ExecConfig) bool {
	words := append([]string{filepath.Base(cfg.Command)}, cfg.Args...)
	for _, w := range words {
		if strings.Contains(w, "oidc-login") || strings.Contains(w, "kubelogin") {
			return true
		}
	}
	return cfg.InteractiveMode == clientcmdapi.AlwaysExecInteractiveMode
}

func (a *execAuth) waitingMessage() string {
	if a.interactive {
		return "Waiting for browser login (" + filepath.Base(a.cfg.Command) + ")"
	}
	return "Waiting for credential plugin " + filepath.Base(a.cfg.Command)
}

// getToken returns a cached token or runs the plugin. Concurrent callers share one run.
func (a *execAuth) getToken(ctx context.Context) (string, error) {
	a.mu.Lock()
	if a.token != "" && (a.expiry.IsZero() || time.Until(a.expiry) > 10*time.Second) {
		t := a.token
		a.mu.Unlock()
		return t, nil
	}
	run := a.running
	if run == nil {
		run = a.startLocked()
	}
	a.mu.Unlock()
	select {
	case <-run.done:
		return run.token, run.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (a *execAuth) startLocked() *execRun {
	runCtx, cancel := context.WithTimeout(context.Background(), a.timeout)
	run := &execRun{done: make(chan struct{}), cancel: cancel}
	a.running = run
	go func() {
		defer cancel()
		waitTimer := time.AfterFunc(a.waitDelay, func() {
			if a.onWaiting != nil {
				a.onWaiting(a.waitingMessage())
			}
		})
		tok, exp, err := a.run(runCtx)
		waitTimer.Stop()
		a.mu.Lock()
		run.token, run.expiry, run.err = tok, exp, err
		if err == nil {
			a.token, a.expiry = tok, exp
		}
		a.running = nil
		a.mu.Unlock()
		close(run.done)
		if a.onDone != nil {
			a.onDone()
		}
	}()
	return run
}

// invalidate drops a cached token after the server rejected it.
func (a *execAuth) invalidate(token string) {
	a.mu.Lock()
	if a.token == token {
		a.token = ""
	}
	a.mu.Unlock()
}

// cancel kills a running plugin.
func (a *execAuth) cancel() {
	a.mu.Lock()
	run := a.running
	a.mu.Unlock()
	if run != nil {
		run.cancel()
	}
}

func (a *execAuth) run(ctx context.Context) (string, time.Time, error) {
	env := a.env()
	for _, e := range a.cfg.Env {
		env = append(env, e.Name+"="+e.Value)
	}
	info := map[string]any{
		"apiVersion": a.cfg.APIVersion,
		"kind":       "ExecCredential",
		"spec":       map[string]any{"interactive": false},
	}
	infoJSON, _ := json.Marshal(info)
	env = append(env, "KUBERNETES_EXEC_INFO="+string(infoJSON))

	cmdPath, err := lookPathIn(a.cfg.Command, envValue(env, "PATH"))
	if err != nil {
		hint := ""
		if a.cfg.InstallHint != "" {
			hint = a.cfg.InstallHint
		}
		return "", time.Time{}, &api.Error{Kind: api.ErrAuth, Message: fmt.Sprintf("credential plugin %q not found in PATH", a.cfg.Command), Detail: strings.TrimSpace("PATH=" + envValue(env, "PATH") + "\n" + hint)}
	}
	cmd := exec.Command(cmdPath, a.cfg.Args...)
	cmd.Env = env
	var stdout bytes.Buffer
	stderr := &limitedBuffer{max: 64 << 10}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return "", time.Time{}, &api.Error{Kind: api.ErrAuth, Message: fmt.Sprintf("starting credential plugin %q: %v", a.cfg.Command, err)}
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	select {
	case err = <-waitErr:
	case <-ctx.Done():
		killGroup(cmd.Process.Pid)
		<-waitErr
		msg := fmt.Sprintf("credential plugin %q timed out after %s", a.cfg.Command, a.timeout)
		if errors.Is(ctx.Err(), context.Canceled) {
			msg = fmt.Sprintf("credential plugin %q was cancelled", a.cfg.Command)
		}
		return "", time.Time{}, &api.Error{Kind: api.ErrAuth, Message: msg, Detail: stderr.String()}
	}
	if err != nil {
		return "", time.Time{}, &api.Error{Kind: api.ErrAuth, Message: fmt.Sprintf("credential plugin %q failed: %v", a.cfg.Command, err), Detail: stderr.String()}
	}
	var cred struct {
		Status *struct {
			Token               string     `json:"token"`
			ExpirationTimestamp *time.Time `json:"expirationTimestamp"`
			ClientCertData      string     `json:"clientCertificateData"`
		} `json:"status"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &cred); err != nil || cred.Status == nil {
		return "", time.Time{}, &api.Error{Kind: api.ErrAuth, Message: fmt.Sprintf("credential plugin %q returned invalid output", a.cfg.Command), Detail: stderr.String()}
	}
	if cred.Status.Token == "" {
		if cred.Status.ClientCertData != "" {
			// TODO: SUPPORT CLIENT CERTIFICATE CREDENTIALS FROM EXEC PLUGINS.
			return "", time.Time{}, &api.Error{Kind: api.ErrAuth, Message: "credential plugin returned a client certificate, which luns does not support yet"}
		}
		return "", time.Time{}, &api.Error{Kind: api.ErrAuth, Message: fmt.Sprintf("credential plugin %q returned no token", a.cfg.Command), Detail: stderr.String()}
	}
	var exp time.Time
	if cred.Status.ExpirationTimestamp != nil {
		exp = *cred.Status.ExpirationTimestamp
	}
	return cred.Status.Token, exp, nil
}

// wrap returns a RoundTripper that adds the plugin's bearer token.
func (a *execAuth) wrap(rt http.RoundTripper) http.RoundTripper {
	return &authRoundTripper{a: a, next: rt}
}

type authRoundTripper struct {
	a    *execAuth
	next http.RoundTripper
}

// authError carries a credential plugin failure through the HTTP client.
type authError struct{ err *api.Error }

func (e *authError) Error() string { return e.err.Error() }
func (e *authError) Unwrap() error { return e.err }

func (t *authRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := t.a.getToken(req.Context())
	if err != nil {
		var ae *api.Error
		if errors.As(err, &ae) {
			return nil, &authError{err: ae}
		}
		return nil, err
	}
	r2 := req.Clone(req.Context())
	r2.Header.Set("Authorization", "Bearer "+tok)
	resp, err := t.next.RoundTrip(r2)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.a.invalidate(tok)
	}
	return resp, err
}

func lookPathIn(file, pathEnv string) (string, error) {
	if strings.Contains(file, "/") {
		if isExecutable(file) {
			return file, nil
		}
		return "", fmt.Errorf("%s is not executable", file)
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		p := filepath.Join(dir, file)
		if isExecutable(p) {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}

func isExecutable(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], key+"="); ok {
			return v
		}
	}
	return ""
}

func killGroup(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

// pluginEnv builds the environment for exec plugins from the core env and the config PATH override.
func (c *Core) pluginEnv() []string {
	env := append([]string(nil), c.opts.Env...)
	if p := c.cfg.get().Env.Path; p != "" {
		cur := envValue(env, "PATH")
		if cur != "" {
			p = p + string(os.PathListSeparator) + cur
		}
		env = append(env, "PATH="+p)
	}
	return env
}
