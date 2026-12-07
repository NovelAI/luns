// Package tui is the luns terminal UI. It drives core in-process and renders
// with Bubble Tea. cmd/luns parses flags and calls Run.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// Options configures Run.
type Options struct {
	Core core.Options
	// StateDir holds the saved tabs and the log file. Default: $XDG_STATE_HOME/luns, else ~/.local/state/luns.
	StateDir string
	// Context opens a tab on that context's Pods in addition to the saved tabs.
	Context string
	// Input and Output default to the terminal.
	Input  io.Reader
	Output io.Writer
	// Width and Height fix the terminal size when Output is not a terminal, for tests.
	Width, Height int
	// Env is the environment for $VISUAL, $EDITOR, $PAGER, and the programs they name. Default: os.Environ().
	Env []string
	// Log receives the log. Default: LogPath(StateDir), opened by Run.
	Log io.Writer
}

// LogPath returns the log file path for a state dir.
func LogPath(stateDir string) string {
	if stateDir == "" {
		stateDir = defaultStateDir()
	}
	return filepath.Join(stateDir, "luns.log")
}

// ErrPanic wraps a panic that ended the program. The terminal is restored by then.
type ErrPanic struct {
	Value   string
	LogPath string
}

func (e *ErrPanic) Error() string {
	return "luns crashed: " + e.Value + "\nthe stack trace is in " + e.LogPath
}

// Run starts core and the TUI and blocks until the user quits or ctx ends.
func Run(ctx context.Context, opts Options) error {
	if opts.StateDir == "" {
		opts.StateDir = defaultStateDir()
	}
	if opts.Env == nil {
		opts.Env = os.Environ()
	}
	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		return err
	}
	logPath := LogPath(opts.StateDir)
	if opts.Log == nil {
		f, err := OpenLog(opts.StateDir)
		if err != nil {
			return err
		}
		defer f.Close()
		opts.Log = f
	}
	logger := slog.New(slog.NewTextHandler(opts.Log, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logger.Info("starting luns tui")
	if opts.Core.Logger == nil {
		opts.Core.Logger = logger
	}
	c, err := core.New(opts.Core)
	if err != nil {
		return err
	}
	defer c.Close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := &model{
		c: c, opts: opts, log: logger, ctx: ctx,
		statePath: filepath.Join(opts.StateDir, "tui-state.json"),
		w:         opts.Width, h: opts.Height, now: time.Now(),
		contexts:  c.Contexts(),
		resources: map[string][]api.ResourceKind{},
		cfg:       c.Config().Config,
		announce:  map[api.PortForwardID]bool{},
	}
	st, msg := loadState(m.statePath)
	m.restore(st)
	if msg != "" {
		m.setMsg(msg, true)
	}
	if opts.Context != "" {
		_ = m.focusOrOpen(opts.Context, false)
	}
	if len(m.tabs) == 0 {
		m.openContexts(false)
	}
	if cs := c.Config(); cs.Error != nil {
		m.setMsg("config: "+oneLine(cs.Error.Message)+" (the last valid config stays in effect)", true)
	}

	// The program does not get ctx through tea.WithContext. A cancelled
	// context kills the program, and Program.shutdown(kill=true) in
	// bubbletea v2.1.2 (tea.go) then closes the input cancelreader without
	// waiting for the read loop, whose goroutine in ultraviolet's
	// TerminalReader.StreamEvents still calls File.Fd on it: a data race the
	// race detector reports on Linux. Quitting takes the normal shutdown,
	// which waits for the read loop first.
	popts := []tea.ProgramOption{tea.WithEnvironment(opts.Env)}
	if opts.Input != nil {
		popts = append(popts, tea.WithInput(opts.Input))
	}
	if opts.Output != nil {
		popts = append(popts, tea.WithOutput(opts.Output))
	}
	if opts.Width > 0 && opts.Height > 0 {
		popts = append(popts, tea.WithWindowSize(opts.Width, opts.Height))
	}
	p := tea.NewProgram(m, popts...)

	events, unsub := c.Subscribe()
	defer unsub()
	go func() {
		for ev := range events {
			p.Send(coreEventMsg{ev})
		}
	}()
	stopped := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-stopped:
			return
		}
		p.Quit()
		// A program blocked in a foreground process, such as $EDITOR, cannot
		// handle the quit message; kill it after a grace period.
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			p.Kill()
		}
	}()
	_, err = p.Run()
	close(stopped)
	m.save()
	logger.Info("luns tui stopped", "err", err)
	if m.panicked != nil {
		return &ErrPanic{Value: firstLine(*m.panicked), LogPath: logPath}
	}
	if errors.Is(err, tea.ErrProgramPanic) {
		return &ErrPanic{Value: "panic in a background command", LogPath: logPath}
	}
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return nil
	}
	return err
}

func firstLine(s string) string {
	for i, r := range s {
		if r == '\n' {
			return s[:i]
		}
	}
	return s
}

// OpenLog opens the log file in a state dir for appending, rotating it once it passes 10 MiB.
func OpenLog(stateDir string) (*os.File, error) {
	path := LogPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() > 10<<20 {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening log file: %w", err)
	}
	return f, nil
}
