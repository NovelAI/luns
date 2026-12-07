package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/NovelAI/luns/core/api"
)

// shellCommand starts bash when the container has it and sh otherwise.
var shellCommand = []string{"/bin/sh", "-c", "command -v bash >/dev/null 2>&1 && exec bash || exec sh"}

type execSession struct {
	id     api.ExecID
	ctx    context.Context
	cancel context.CancelFunc
	stdinW *io.PipeWriter
	sizes  chan remotecommand.TerminalSize

	mu     sync.Mutex
	status api.ExecStatus
}

type sizeQueue struct {
	ctx context.Context
	ch  chan remotecommand.TerminalSize
}

func (q *sizeQueue) Next() *remotecommand.TerminalSize {
	select {
	case s := <-q.ch:
		return &s
	case <-q.ctx.Done():
		return nil
	}
}

type funcWriter func([]byte)

func (f funcWriter) Write(p []byte) (int, error) {
	b := make([]byte, len(p))
	copy(b, p)
	f(b)
	return len(p), nil
}

// StartExec runs a command in a pod container with a TTY. An empty command
// starts bash, falling back to sh. out receives terminal output. Exit status
// arrives as an exec status event.
func (c *Core) StartExec(ref api.ObjectRef, container string, command []string, cols, rows uint16, out func([]byte)) (api.ExecID, error) {
	if len(command) == 0 {
		command = shellCommand
	}
	q := url.Values{}
	for _, a := range command {
		q.Add("command", a)
	}
	return c.startSession(ref, container, "exec", q, true, true, cols, rows, out)
}

// StartAttach attaches a terminal to the main process of a pod container, as
// kubectl attach -it does. As in kubectl, stdin and the TTY are requested only
// when the container spec enables them, so a process without stdin is
// attached for output only and ExecInput then has no effect. The session
// works like an exec session: ExecInput, ExecResize, and CloseExec take its
// ID, and its end arrives as an exec status event. Closing it detaches
// without stopping the process.
func (c *Core) StartAttach(ref api.ObjectRef, container string, cols, rows uint16, out func([]byte)) (api.ExecID, error) {
	_, ref, pod, err := c.getPod(c.ctx, ref)
	if err != nil {
		return "", err
	}
	if container == "" {
		container = defaultContainer(pod)
	}
	var ct *corev1.Container
	for _, list := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers, nil} {
		for i := range list {
			if list[i].Name == container {
				ct = &list[i]
			}
		}
	}
	if ct == nil {
		return "", &api.Error{Kind: api.ErrNotFound, Message: fmt.Sprintf("pod %s has no container %q", ref.Name, container)}
	}
	return c.startSession(ref, container, "attach", url.Values{}, ct.Stdin, ct.Stdin && ct.TTY, cols, rows, out)
}

// startSession streams a session through the exec or attach subresource of a
// pod. Without a TTY, stderr goes to out as well.
func (c *Core) startSession(ref api.ObjectRef, container, subresource string, q url.Values, stdin, tty bool, cols, rows uint16, out func([]byte)) (api.ExecID, error) {
	cl, ref, _, err := c.resolveRef(c.ctx, ref)
	if err != nil {
		return "", err
	}
	if ref.GVR.Resource != "pods" {
		return "", &api.Error{Kind: api.ErrInvalid, Message: subresource + " needs a pod"}
	}
	q.Set("stdin", strconv.FormatBool(stdin))
	q.Set("stdout", "true")
	q.Set("tty", strconv.FormatBool(tty))
	if !tty {
		q.Set("stderr", "true")
	}
	if container != "" {
		q.Set("container", container)
	}
	cl.mu.Lock()
	cfg, host := rest.CopyConfig(cl.restCfg), cl.host
	cl.mu.Unlock()
	u, err := url.Parse(host + objectPath(ref.GVR, ref.Namespace, ref.Name) + "/" + subresource + "?" + q.Encode())
	if err != nil {
		return "", err
	}
	exec, err := newExecutor(cfg, u)
	if err != nil {
		return "", classify(err)
	}
	ctx, cancel := context.WithCancel(cl.ctx)
	pr, pw := io.Pipe()
	s := &execSession{
		id: api.ExecID(c.newID("x")), ctx: ctx, cancel: cancel, stdinW: pw,
		sizes: make(chan remotecommand.TerminalSize, 4),
	}
	s.status = api.ExecStatus{ID: s.id, Running: true}
	if cols > 0 && rows > 0 {
		s.sizes <- remotecommand.TerminalSize{Width: cols, Height: rows}
	}
	c.mu.Lock()
	c.execs[s.id] = s
	c.mu.Unlock()
	c.publish(api.Event{Type: api.EvExecStatus, ExecStatus: &api.ExecStatus{ID: s.id, Running: true}})
	go func() {
		opts := remotecommand.StreamOptions{Stdout: funcWriter(out), Tty: tty}
		if stdin {
			opts.Stdin = pr
		}
		if tty {
			opts.TerminalSizeQueue = &sizeQueue{ctx: ctx, ch: s.sizes}
		} else {
			opts.Stderr = funcWriter(out)
		}
		err := exec.StreamWithContext(ctx, opts)
		// client-go copies stdin in a goroutine that outlives the stream and
		// is blocked reading the pipe. Closing the write end gives it EOF, so
		// the copy ends cleanly; closing the read end instead made it log
		// "Copying stdin failed: io: read/write on closed pipe".
		pw.Close()
		s.mu.Lock()
		s.status.Running = false
		var exitErr utilexec.CodeExitError
		switch {
		case err == nil:
			s.status.ExitCode = ptr(0)
		case errors.As(err, &exitErr):
			s.status.ExitCode = ptr(exitErr.Code)
		case ctx.Err() != nil:
		default:
			s.status.Error = classify(err)
		}
		st := s.status
		s.mu.Unlock()
		c.publish(api.Event{Type: api.EvExecStatus, ExecStatus: &st})
		c.mu.Lock()
		delete(c.execs, s.id)
		c.mu.Unlock()
		cancel()
	}()
	return s.id, nil
}

func newExecutor(cfg *rest.Config, u *url.URL) (remotecommand.Executor, error) {
	ws, err := remotecommand.NewWebSocketExecutor(cfg, http.MethodGet, u.String())
	if err != nil {
		return nil, err
	}
	spdy, err := remotecommand.NewSPDYExecutor(cfg, http.MethodPost, u)
	if err != nil {
		return nil, err
	}
	return remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
}

func (c *Core) getExec(id api.ExecID) *execSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.execs[id]
}

// ExecInput writes to an exec session's stdin.
func (c *Core) ExecInput(id api.ExecID, data []byte) error {
	s := c.getExec(id)
	if s == nil {
		return &api.Error{Kind: api.ErrNotFound, Message: "no such exec session"}
	}
	_, err := s.stdinW.Write(data)
	return err
}

// ExecResize changes an exec session's terminal size.
func (c *Core) ExecResize(id api.ExecID, cols, rows uint16) {
	s := c.getExec(id)
	if s == nil {
		return
	}
	select {
	case s.sizes <- remotecommand.TerminalSize{Width: cols, Height: rows}:
	default:
	}
}

// CloseExec ends an exec session.
func (c *Core) CloseExec(id api.ExecID) {
	if s := c.getExec(id); s != nil {
		s.stdinW.Close()
		s.cancel()
	}
}
