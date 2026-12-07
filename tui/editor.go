package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"sigs.k8s.io/yaml"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// headerPrefix marks the comment lines luns adds at the top of an edited file.
// They are removed before the file is applied.
const headerPrefix = "# luns: "

type editMode int

const (
	editObject editMode = iota
	editCreate
	editConfig
)

// editSession is one $EDITOR round trip, possibly reopened after errors, as kubectl edit does.
type editSession struct {
	mode     editMode
	ref      api.ObjectRef
	context  string
	original string
	path     string
	file     string
}

type editMsg struct {
	s   *editSession
	err error
}

type editDoneMsg struct {
	s   *editSession
	run *editRun
	err error
}

type applyMsg struct {
	s    *editSession
	text string
	res  api.ApplyResult
}

func (m *model) startEdit(ref api.ObjectRef) tea.Cmd {
	parent := m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		det, err := m.c.Get(ctx, ref)
		if err != nil {
			return editMsg{err: err}
		}
		return editMsg{s: &editSession{mode: editObject, ref: det.Ref, context: ref.Context, original: det.YAML}}
	}
}

func (m *model) startCreate() tea.Cmd {
	t := m.tab()
	if t == nil {
		m.setMsg("open a context first (:ctx)", true)
		return nil
	}
	ns := m.contextInfo(t.context).Namespace
	if p := t.top(); p.kind == pageTable && len(p.spec.Namespaces) > 0 {
		ns = p.spec.Namespaces[0]
	}
	if ns == "" {
		ns = "default"
	}
	tmpl := fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\n  namespace: %s\ndata:\n  key: value\n", ns)
	return m.openEditor(&editSession{mode: editCreate, context: t.context, original: tmpl}, "", tmpl)
}

func (m *model) startConfig() tea.Cmd {
	st := m.c.Config()
	raw, err := os.ReadFile(st.Path)
	if err != nil && !os.IsNotExist(err) {
		m.errMsg(err)
		return nil
	}
	text := string(raw)
	if os.IsNotExist(err) {
		text = "# luns config\nkubeconfigs: []\nhighlight: []\n"
	}
	return m.openEditor(&editSession{mode: editConfig, path: st.Path, original: text}, "", text)
}

func (m *model) onEdit(msg editMsg) tea.Cmd {
	if msg.err != nil {
		m.errMsg(msg.err)
		return nil
	}
	return m.openEditor(msg.s, "", msg.s.original)
}

// openEditor runs an edit session with the TUI suspended. The whole loop runs inside one suspend:
// the editor opens, the result is validated or applied through core, and on an error or conflict
// the editor reopens with the problem at the top, as kubectl edit does. Returning to the TUI between
// rounds would restore the terminal once per round, and bubbletea v2.1.3 starts an unsynchronized
// terminal size check on every restore (Program.checkResize from RestoreTerminal), so two rounds in
// quick succession raced. The session leaves the loop when it is done, cancelled, or needs a
// protected-namespace confirmation, which the TUI prompts for.
func (m *model) openEditor(s *editSession, problem, text string) tea.Cmd {
	if s.file == "" {
		f, err := os.CreateTemp("", "luns-edit-*.yaml")
		if err != nil {
			m.errMsg(err)
			return nil
		}
		f.Close()
		s.file = f.Name()
	}
	run := &editRun{s: s, c: m.c, ctx: m.ctx, editor: m.editorCommand(), env: m.opts.Env, problem: problem, text: text, log: m.log}
	return tea.Exec(run, func(err error) tea.Msg { return editDoneMsg{s: s, run: run, err: err} })
}

// editRun is the edit loop that runs while the TUI is suspended.
type editRun struct {
	s       *editSession
	c       *core.Core
	ctx     context.Context
	editor  []string
	env     []string
	problem string
	text    string
	log     interface{ Info(string, ...any) }

	stdin          io.Reader
	stdout, stderr io.Writer

	// Outcome, read by onEditDone after Run returns.
	cancelled bool
	done      string     // the success message
	protected *api.Error // apply needs this confirmation
	applied   string     // the text to apply after confirmation
}

func (r *editRun) SetStdin(in io.Reader)   { r.stdin = in }
func (r *editRun) SetStdout(out io.Writer) { r.stdout = out }
func (r *editRun) SetStderr(err io.Writer) { r.stderr = err }

func (r *editRun) Run() error {
	s := r.s
	problem, text := r.problem, r.text
	for {
		var h strings.Builder
		h.WriteString(headerPrefix + "Edit and save to apply. Saving without changes, or saving an\n")
		h.WriteString(headerPrefix + "empty file, cancels. Lines starting with \"# luns:\" are removed.\n")
		if problem != "" {
			h.WriteString(headerPrefix + "\n")
			for _, l := range strings.Split(strings.TrimRight(problem, "\n"), "\n") {
				h.WriteString(headerPrefix + l + "\n")
			}
		}
		if err := os.WriteFile(s.file, []byte(h.String()+text), 0o600); err != nil {
			return err
		}
		cmd := exec.Command(r.editor[0], append(r.editor[1:], s.file)...)
		cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = r.env, r.stdin, r.stdout, r.stderr
		r.log.Info("running editor", "cmd", cmd.Args)
		if err := cmd.Run(); err != nil {
			return err
		}
		raw, err := os.ReadFile(s.file)
		if err != nil {
			return err
		}
		text = stripHeader(string(raw))
		if strings.TrimSpace(text) == "" || text == s.original {
			r.cancelled = true
			return nil
		}
		if s.mode == editConfig {
			if _, err := core.ParseConfig([]byte(text)); err != nil {
				problem = "error: " + err.Error()
				continue
			}
			if err := writeAtomic(s.path, []byte(text)); err != nil {
				return err
			}
			r.done = "saved config " + s.path
			return nil
		}
		fmt.Fprintln(r.stdout, "luns: applying…")
		res := r.apply(text, "")
		if res.OK {
			r.done = appliedMessage(s, res)
			return nil
		}
		e := res.Error
		if e == nil {
			e = &api.Error{Kind: api.ErrInternal, Message: "apply failed"}
		}
		switch e.Kind {
		case api.ErrProtected:
			r.protected, r.applied = e, text
			return nil
		case api.ErrConflict:
			text, problem = conflictRetry(text, res, e)
		default:
			problem = applyProblem(e)
		}
	}
}

func (r *editRun) apply(text, confirm string) api.ApplyResult {
	ctx, cancel := context.WithTimeout(r.ctx, time.Minute)
	defer cancel()
	if r.s.mode == editCreate {
		return r.c.Create(ctx, r.s.context, text)
	}
	return r.c.Edit(ctx, r.s.ref, text, confirm)
}

func appliedMessage(s *editSession, res api.ApplyResult) string {
	name := s.ref.Name
	if res.Result != nil {
		name = res.Result.Ref.Name
	}
	verb := map[editMode]string{editObject: "saved", editCreate: "created"}[s.mode]
	return fmt.Sprintf("%s %s", verb, name)
}

func applyProblem(e *api.Error) string {
	problem := "error: " + string(e.Kind) + ": " + e.Message
	if e.Detail != "" {
		problem += "\n" + e.Detail
	}
	return problem
}

// conflictRetry puts the server's resourceVersion in the text, so saving it again applies the edit
// over the change shown in the diff.
func conflictRetry(text string, res api.ApplyResult, e *api.Error) (string, string) {
	var cur struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if yaml.Unmarshal([]byte(res.Current), &cur) == nil && cur.Metadata.ResourceVersion != "" {
		text = rvLine.ReplaceAllLiteralString(text, fmt.Sprintf("  resourceVersion: %q", cur.Metadata.ResourceVersion))
	}
	problem := "Conflict: the object changed on the server since you opened it.\n" +
		oneLine(e.Message) + "\n" +
		"Diff of the server's object against your edit:\n" + strings.TrimRight(res.Diff, "\n") + "\n" +
		"Save again to apply your version over the server's."
	return text, problem
}

func (m *model) getenv(key string) string {
	for i := len(m.opts.Env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(m.opts.Env[i], key+"="); ok {
			return v
		}
	}
	return ""
}

// editorCommand is $VISUAL, then $EDITOR, then vi.
func (m *model) editorCommand() []string {
	for _, k := range []string{"VISUAL", "EDITOR"} {
		if f := strings.Fields(m.getenv(k)); len(f) > 0 {
			return f
		}
	}
	return []string{"vi"}
}

func stripHeader(text string) string {
	lines := strings.SplitAfter(text, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(lines[i], strings.TrimSpace(headerPrefix)) {
		i++
	}
	return strings.Join(lines[i:], "")
}

func (m *model) finishEdit(s *editSession) {
	if s.file != "" {
		_ = os.Remove(s.file)
	}
}

func (m *model) onEditDone(msg editDoneMsg) tea.Cmd {
	s, r := msg.s, msg.run
	switch {
	case msg.err != nil:
		m.finishEdit(s)
		m.setMsg("editor failed: "+oneLine(msg.err.Error()), true)
	case r.cancelled:
		m.finishEdit(s)
		m.setMsg("edit cancelled: no changes", false)
	case r.protected != nil:
		text := r.applied
		m.protectedPrompt(r.protected, func(m *model, confirm string) tea.Cmd { return m.apply(s, text, confirm) }, func(m *model) tea.Cmd {
			m.finishEdit(s)
			return nil
		})
	default:
		m.finishEdit(s)
		m.setMsg(r.done, false)
	}
	return nil
}

// apply applies the edit with a protected-namespace confirmation, after the TUI prompted for it.
func (m *model) apply(s *editSession, text, confirm string) tea.Cmd {
	parent := m.ctx
	m.setMsg("applying…", false)
	return func() tea.Msg {
		r := &editRun{s: s, c: m.c, ctx: parent}
		return applyMsg{s: s, text: text, res: r.apply(text, confirm)}
	}
}

var rvLine = regexp.MustCompile(`(?m)^  resourceVersion: .*$`)

// onApply handles the result of an apply after a protected-namespace confirmation. A failure other
// than the confirmation itself reopens the editor with the problem.
func (m *model) onApply(msg applyMsg) tea.Cmd {
	s, res := msg.s, msg.res
	if res.OK {
		m.finishEdit(s)
		m.setMsg(appliedMessage(s, res), false)
		return nil
	}
	e := res.Error
	if e == nil {
		e = &api.Error{Kind: api.ErrInternal, Message: "apply failed"}
	}
	switch e.Kind {
	case api.ErrProtected:
		m.finishEdit(s)
		m.setMsg("edit failed: "+oneLine(e.Message), true)
		return nil
	case api.ErrConflict:
		text, problem := conflictRetry(msg.text, res, e)
		return m.openEditor(s, problem, text)
	}
	return m.openEditor(s, applyProblem(e), msg.text)
}

// writeAtomic writes a file through a temporary file in the same directory and a rename.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".luns-*.tmp")
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return err
	}
	return os.Rename(f.Name(), path)
}
