package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"
	"github.com/muesli/cancelreader"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

type execDoneMsg struct {
	ref    api.ObjectRef
	attach bool
	err    error
}

// shellCmd hands the terminal to an exec session, as kubectl exec -it does.
// It implements tea.ExecCommand, so Bubble Tea suspends the TUI while it runs.
type shellCmd struct {
	ctx       context.Context
	c         *core.Core
	ref       api.ObjectRef
	container string
	cols      int
	rows      int
	stdin     io.Reader
	stdout    io.Writer
	// attach connects to the container's main process instead of starting a shell.
	attach bool
}

func (s *shellCmd) SetStdin(r io.Reader)  { s.stdin = r }
func (s *shellCmd) SetStdout(w io.Writer) { s.stdout = w }
func (s *shellCmd) SetStderr(io.Writer)   {}

func termSize(w io.Writer) (int, int, bool) {
	if f, ok := w.(*os.File); ok && term.IsTerminal(f.Fd()) {
		if c, r, err := term.GetSize(f.Fd()); err == nil {
			return c, r, true
		}
	}
	return 0, 0, false
}

func (s *shellCmd) Run() error {
	events, unsub := s.c.Subscribe()
	defer unsub()
	cols, rows := s.cols, s.rows
	if c, r, ok := termSize(s.stdout); ok {
		cols, rows = c, r
	}
	if f, ok := s.stdin.(*os.File); ok && term.IsTerminal(f.Fd()) {
		old, err := term.MakeRaw(f.Fd())
		if err != nil {
			return err
		}
		defer term.Restore(f.Fd(), old)
	}
	var mu sync.Mutex
	write := func(b []byte) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = s.stdout.Write(b)
	}
	target := nsName(s.ref)
	if s.container != "" {
		target += " [" + s.container + "]"
	}
	var id api.ExecID
	var err error
	if s.attach {
		write([]byte("\x1b[2J\x1b[H" + "luns: attached to " + target + "; the session ends when the process exits\r\n"))
		id, err = s.c.StartAttach(s.ref, s.container, uint16(cols), uint16(rows), write)
	} else {
		write([]byte("\x1b[2J\x1b[H" + "luns: shell in " + target + "; exit the shell to return\r\n"))
		id, err = s.c.StartExec(s.ref, s.container, nil, uint16(cols), uint16(rows), write)
	}
	if err != nil {
		return err
	}
	cr, err := cancelreader.NewReader(s.stdin)
	if err != nil {
		s.c.CloseExec(id)
		return err
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		for {
			n, err := cr.Read(buf)
			if n > 0 {
				_ = s.c.ExecInput(id, append([]byte(nil), buf[:n]...))
			}
			if err != nil {
				return
			}
		}
	}()
	// Stop reading before Bubble Tea takes the input back, so no key is lost to the old session.
	defer func() {
		cr.Cancel()
		select {
		case <-readDone:
		case <-time.After(500 * time.Millisecond):
		}
		cr.Close()
	}()
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	for {
		select {
		case <-s.ctx.Done():
			s.c.CloseExec(id)
			return s.ctx.Err()
		case <-winch:
			if c, r, ok := termSize(s.stdout); ok {
				s.c.ExecResize(id, uint16(c), uint16(r))
			}
		case ev, ok := <-events:
			if !ok {
				return fmt.Errorf("core closed")
			}
			if ev.Type != api.EvExecStatus || ev.ExecStatus.ID != id || ev.ExecStatus.Running {
				continue
			}
			st := ev.ExecStatus
			switch {
			case st.Error != nil:
				return st.Error
			case st.ExitCode != nil && *st.ExitCode != 0:
				return fmt.Errorf("exited with code %d", *st.ExitCode)
			}
			return nil
		}
	}
}

func (m *model) startShell(ref api.ObjectRef, container string, attach bool) tea.Cmd {
	s := &shellCmd{ctx: m.ctx, c: m.c, ref: ref, container: container, cols: m.w, rows: m.h, attach: attach}
	return tea.Exec(s, func(err error) tea.Msg { return execDoneMsg{ref: ref, attach: attach, err: err} })
}

func (m *model) onExecDone(msg execDoneMsg) {
	what := "shell in "
	if msg.attach {
		what = "attach to "
	}
	if msg.err != nil {
		m.setMsg(what+nsName(msg.ref)+": "+oneLine(msg.err.Error()), true)
		return
	}
	m.setMsg(what+nsName(msg.ref)+" ended", false)
}
