package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// ---- marks ----

func (m *model) toggleMark(p *page, row api.Row) {
	if p.marks == nil {
		p.marks = map[string]api.ObjectRef{}
	}
	if _, ok := p.marks[row.Key]; ok {
		delete(p.marks, row.Key)
	} else {
		p.marks[row.Key] = row.Ref
	}
	p.lastMark = p.sel
	m.move(1)
}

// markRange marks the rows from the last mark to the selection.
func (m *model) markRange(p *page) {
	if p.lastMark < 0 || p.id == "" {
		m.setMsg("mark a row with space first", true)
		return
	}
	lo, hi := min(p.lastMark, p.sel), max(p.lastMark, p.sel)
	w, err := m.c.Window(p.id, lo, hi-lo+1)
	if err != nil {
		m.errMsg(err)
		return
	}
	if p.marks == nil {
		p.marks = map[string]api.ObjectRef{}
	}
	for _, r := range w.Rows {
		p.marks[r.Key] = r.Ref
	}
	p.lastMark = p.sel
}

// targets returns the marked objects of a table, or the selected one when nothing is marked.
func (m *model) targets(p *page, selected api.ObjectRef) []api.ObjectRef {
	if len(p.marks) == 0 {
		return []api.ObjectRef{selected}
	}
	out := make([]api.ObjectRef, 0, len(p.marks))
	for _, r := range p.marks {
		out = append(out, r)
	}
	sortRefs(out)
	return out
}

func sortRefs(refs []api.ObjectRef) {
	for i := 1; i < len(refs); i++ {
		for j := i; j > 0 && nsName(refs[j]) < nsName(refs[j-1]); j-- {
			refs[j], refs[j-1] = refs[j-1], refs[j]
		}
	}
}

// describeTargets names the objects of an action: "pod ns/a" for one, "3 pods" for several.
func (m *model) describeTargets(refs []api.ObjectRef) string {
	kind := m.singular(refs[0].GVR)
	if len(refs) == 1 {
		return kind + " " + nsName(refs[0])
	}
	return fmt.Sprintf("%d %ss", len(refs), kind)
}

func listNames(refs []api.ObjectRef) string {
	names := make([]string, 0, len(refs))
	for i, r := range refs {
		if i == 8 {
			names = append(names, fmt.Sprintf("and %d more", len(refs)-8))
			break
		}
		names = append(names, nsName(r))
	}
	return strings.Join(names, ", ")
}

// ---- confirmations ----

var propagations = []string{string(api.PropagationBackground), string(api.PropagationForeground), string(api.PropagationOrphan)}

// deleteDialog asks how to delete the objects. Deleting one pod needs only
// a yes; one object of another kind needs its name typed; several marked
// objects need their count typed.
func (m *model) deleteDialog(p *page, refs []api.ObjectRef) {
	what := m.describeTargets(refs)
	title := []string{sgr(fmt.Sprintf("Delete %s in %s?", what, refs[0].Context), bold)}
	if len(refs) > 1 {
		title = append(title, listNames(refs))
	}
	f := &form{title: title, fields: []*formField{
		{label: "Propagation", kind: fieldChoice, choices: propagations},
		{label: "Force (grace period 0)", kind: fieldBool},
	}}
	want := ""
	switch {
	case len(refs) > 1:
		want = strconv.Itoa(len(refs))
		f.fields = append(f.fields, &formField{label: fmt.Sprintf("Type %s to confirm", want), kind: fieldText})
	case !isPod(refs[0].GVR):
		want = refs[0].Name
		f.fields = append(f.fields, &formField{label: fmt.Sprintf("Type %q to confirm", want), kind: fieldText})
	}
	if want != "" {
		f.focus = len(f.fields) - 1
	}
	f.onSubmit = func(m *model, f *form) tea.Cmd {
		if want != "" && strings.TrimSpace(f.fields[2].text) != want {
			m.setMsg(fmt.Sprintf("confirmation %q does not match %q; nothing was deleted", f.fields[2].text, want), true)
			return nil
		}
		opts := api.DeleteOptions{Propagation: api.DeletePropagation(propagations[f.fields[0].choice]), Force: f.fields[1].on}
		p.marks, p.lastMark = nil, -1
		return m.bulk(&bulkOp{verb: "delete", past: "deleted", refs: refs, run: func(ctx context.Context, ref api.ObjectRef, confirm string) error {
			return m.c.DeleteWithOptions(ctx, ref, opts, confirm)
		}})
	}
	m.openForm(f)
}

// killDialog deletes pods with grace period 0 after a yes, or after their count for several.
func (m *model) killDialog(refs []api.ObjectRef) {
	op := &bulkOp{verb: "kill", past: "killed", refs: refs, run: func(ctx context.Context, ref api.ObjectRef, confirm string) error {
		return m.c.DeleteNow(ctx, ref, confirm)
	}}
	p := m.page()
	if len(refs) == 1 {
		m.ask(fmt.Sprintf("Kill pod %s in %s with grace period 0?", nsName(refs[0]), refs[0].Context), func(m *model) tea.Cmd {
			p.marks, p.lastMark = nil, -1
			return m.bulk(op)
		})
		return
	}
	want := strconv.Itoa(len(refs))
	m.input(fmt.Sprintf("Kill %d pods with grace period 0 (%s)? Type %s to confirm:", len(refs), listNames(refs), want), "", func(m *model, text string) tea.Cmd {
		if strings.TrimSpace(text) != want {
			m.setMsg(fmt.Sprintf("confirmation %q does not match %q; nothing was killed", text, want), true)
			return nil
		}
		p.marks, p.lastMark = nil, -1
		return m.bulk(op)
	})
}

func (m *model) restartDialog(refs []api.ObjectRef) {
	p := m.page()
	m.ask(fmt.Sprintf("Restart %s?", m.describeTargets(refs)), func(m *model) tea.Cmd {
		p.marks, p.lastMark = nil, -1
		return m.bulk(&bulkOp{verb: "restart", past: "restarted", refs: refs, run: func(ctx context.Context, ref api.ObjectRef, _ string) error {
			return m.c.Restart(ctx, ref)
		}})
	})
}

// drainDialog asks for the drain options, as k9s does. The defaults drain
// as luns did before the options existed.
func (m *model) drainDialog(ref api.ObjectRef) {
	d := core.DefaultDrainOptions()
	f := &form{
		title: []string{sgr(fmt.Sprintf("Drain node %s in %s?", ref.Name, ref.Context), bold), "Cordons the node, then evicts its pods. DaemonSet and mirror pods are skipped."},
		fields: []*formField{
			{label: "Grace period (seconds, -1 uses each pod's own)", kind: fieldText, text: strconv.Itoa(d.GracePeriodSeconds)},
			{label: "Timeout", kind: fieldText, text: (time.Duration(d.TimeoutSeconds) * time.Second).String()},
			{label: "Delete emptyDir data", kind: fieldBool, on: d.DeleteEmptyDirData},
			{label: "Force pods without a controller", kind: fieldBool, on: d.Force},
			{label: "Disable eviction (delete pods, ignoring disruption budgets)", kind: fieldBool, on: d.DisableEviction},
		},
	}
	f.onSubmit = func(m *model, f *form) tea.Cmd {
		grace, err := strconv.Atoi(strings.TrimSpace(f.fields[0].text))
		if err != nil || grace < -1 {
			m.setMsg(fmt.Sprintf("grace period %q is not a number of seconds", f.fields[0].text), true)
			return nil
		}
		timeout, err := time.ParseDuration(strings.TrimSpace(f.fields[1].text))
		if err != nil || timeout < 0 {
			m.setMsg(fmt.Sprintf("timeout %q is not a duration such as 10m", f.fields[1].text), true)
			return nil
		}
		opts := api.DrainOptions{
			GracePeriodSeconds: grace, TimeoutSeconds: int(timeout.Seconds()),
			DeleteEmptyDirData: f.fields[2].on, Force: f.fields[3].on, DisableEviction: f.fields[4].on,
		}
		return m.act("drain "+ref.Name, "", func(ctx context.Context, confirm string) (any, error) {
			return m.c.DrainWithOptions(ctx, ref.Context, ref.Name, opts, confirm)
		}, func(m *model, res any) tea.Cmd {
			id := res.(api.DrainID)
			st, _ := m.c.DrainStatus(id)
			if st.ID == "" {
				st = api.DrainStatus{ID: id, Node: ref.Name}
			}
			m.drain = &st
			m.ov = &overlay{kind: ovDrain}
			return nil
		})
	}
	m.openForm(f)
}

// ---- bulk actions ----

// bulkOp runs one action over several objects. A protected namespace among
// them stops the run to ask for its confirmation text once; the run then
// continues with the text for every object that needs the same.
type bulkOp struct {
	verb, past string
	refs       []api.ObjectRef
	run        func(ctx context.Context, ref api.ObjectRef, confirm string) error
	confirms   map[string]bool
	next       int
	done       int
	failed     []string
}

type bulkMsg struct {
	op        *bulkOp
	protected *api.Error
}

func (m *model) bulk(op *bulkOp) tea.Cmd {
	if op.confirms == nil {
		op.confirms = map[string]bool{}
	}
	m.setMsg(fmt.Sprintf("%s %s…", op.verb, m.describeTargets(op.refs)), false)
	parent := m.ctx
	return func() tea.Msg {
		for op.next < len(op.refs) {
			ref := op.refs[op.next]
			ctx, cancel := context.WithTimeout(parent, time.Minute)
			err := op.run(ctx, ref, "")
			if ae := asAPIError(err); ae != nil && ae.Kind == api.ErrProtected {
				if !op.confirms[ae.Detail] {
					cancel()
					return bulkMsg{op: op, protected: ae}
				}
				err = op.run(ctx, ref, ae.Detail)
			}
			cancel()
			if err != nil {
				op.failed = append(op.failed, nsName(ref)+": "+oneLine(err.Error()))
			} else {
				op.done++
			}
			op.next++
		}
		return bulkMsg{op: op}
	}
}

func (m *model) onBulk(msg bulkMsg) tea.Cmd {
	op := msg.op
	if ae := msg.protected; ae != nil {
		m.protectedPrompt(ae, func(m *model, text string) tea.Cmd {
			op.confirms[text] = true
			return m.bulk(op)
		}, func(m *model) tea.Cmd {
			m.bulkDone(op, true)
			return nil
		})
		return nil
	}
	m.bulkDone(op, false)
	return nil
}

func (m *model) bulkDone(op *bulkOp, cancelled bool) {
	switch {
	case len(op.refs) == 1 && op.done == 1:
		m.setMsg(op.past+" "+nsName(op.refs[0]), false)
	case len(op.refs) == 1 && len(op.failed) == 1:
		m.setMsg(op.verb+" "+op.failed[0], true)
	case cancelled && op.done == 0:
		// The prompt's message says why nothing changed.
	case cancelled:
		m.setMsg(fmt.Sprintf("%s (%s %d of %d before that)", m.msg, op.past, op.done, len(op.refs)), true)
	case len(op.failed) > 0:
		m.setMsg(fmt.Sprintf("%s %d of %d; failed: %s", op.past, op.done, len(op.refs), strings.Join(op.failed, "; ")), true)
	default:
		m.setMsg(fmt.Sprintf("%s %d %ss", op.past, op.done, m.singular(op.refs[0].GVR)), false)
	}
}
