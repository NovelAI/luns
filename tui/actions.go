package tui

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NovelAI/luns/core/api"
)

var commands = []string{"ctx", "ns", "pf", "create", "config", "help", "q", "quit"}

func (m *model) openCommand() {
	m.prompt = &prompt{kind: promptCommand, label: ":", hist: &m.cmdHist, hpos: len(m.cmdHist),
		onSubmit: func(m *model, text string) tea.Cmd { return m.runCommand(text) }}
}

func (m *model) runCommand(text string) tea.Cmd {
	f := strings.Fields(text)
	if len(f) == 0 {
		return nil
	}
	switch f[0] {
	case "q", "q!", "quit":
		return m.quit()
	case "ctx", "context", "contexts":
		if len(f) > 1 {
			return m.focusOrOpen(f[1], false)
		}
		m.openContexts(false)
		return nil
	case "pf", "portforward", "port-forward", "portforwards", "port-forwards":
		m.ov = &overlay{kind: ovPortForwards}
		return nil
	case "help":
		m.ov = &overlay{kind: ovHelp}
		return nil
	case "create":
		return m.startCreate()
	case "config":
		return m.startConfig()
	case "ns", "namespace":
		p := m.page()
		if p == nil || p.kind != pageTable {
			m.setMsg(":ns applies to a table", true)
			return nil
		}
		if len(f) < 2 {
			m.setMsg("usage: :ns <name>[,<name>...] or :ns all", true)
			return nil
		}
		m.setNamespaces(p, parseNamespaces(f[1]))
		return nil
	}
	t := m.tab()
	if t == nil {
		m.setMsg("open a context first (:ctx)", true)
		return nil
	}
	kinds := m.kindsFor(t.context)
	gvr := api.GVR{Resource: strings.ToLower(f[0])}
	if r, g, ok := strings.Cut(gvr.Resource, "."); ok {
		gvr = api.GVR{Resource: r, Group: g}
	}
	if kinds != nil {
		k, ok := resolveKind(kinds, f[0])
		if !ok {
			m.setMsg(fmt.Sprintf("unknown command or resource type %q", f[0]), true)
			return nil
		}
		gvr = k.GVR
	}
	nss := t.root().spec.Namespaces
	if t.top().kind == pageTable {
		nss = t.top().spec.Namespaces
	}
	if len(f) > 1 {
		nss = parseNamespaces(f[1])
		m.noteNamespaces(t.context, nss)
	}
	p := m.newTable(t.context, gvr, slices.Clone(nss))
	if p.rkind.GVR.Resource != "" && !p.rkind.Namespaced {
		p.spec.Namespaces = nil
	}
	m.replaceRoot(p)
	return nil
}

func parseNamespaces(s string) []string {
	if s == "all" || s == "-A" || s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// candidates returns the completions of the last word of a command line.
func (m *model) candidates(text string) []string {
	words := strings.Fields(text)
	if strings.HasSuffix(text, " ") || len(words) == 0 {
		words = append(words, "")
	}
	last := words[len(words)-1]
	var pool []string
	switch {
	case len(words) == 1:
		pool = append(slices.Clone(commands), "ctx")
		if t := m.tab(); t != nil {
			pool = append(pool, kindNames(m.kindsFor(t.context))...)
		}
	case len(words) == 2 && (words[0] == "ctx" || words[0] == "context"):
		for _, c := range m.contexts {
			pool = append(pool, c.Name)
		}
	default:
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, c := range pool {
		if strings.HasPrefix(c, last) && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) < len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func (m *model) completionHint(text string) string {
	c := m.candidates(text)
	if len(c) == 0 {
		return ""
	}
	if len(c) > 8 {
		c = append(c[:8], "…")
	}
	return strings.Join(c, " ")
}

// complete fills in the last word: the common prefix of the candidates, or the
// shortest candidate when the prefix adds nothing.
func (m *model) complete(text string) string {
	c := m.candidates(text)
	if len(c) == 0 {
		return text
	}
	head := text
	if i := strings.LastIndex(text, " "); i >= 0 {
		head = text[:i+1]
	} else {
		head = ""
	}
	last := strings.TrimPrefix(text, head)
	prefix := c[0]
	for _, s := range c[1:] {
		for !strings.HasPrefix(s, prefix) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	if len(c) == 1 {
		return head + c[0] + " "
	}
	if len(prefix) > len(last) {
		return head + prefix
	}
	return head + c[0]
}

// ---- table keys ----

func (m *model) tableKey(p *page, key string) tea.Cmd {
	switch key {
	case "/":
		m.openFilter()
		return nil
	case "N":
		m.sortBy(p, "Name")
		return nil
	case "A":
		m.sortBy(p, "Age")
		return nil
	case "S":
		m.sortBy(p, "Status")
		return nil
	case "O":
		if cols := m.shownColumns(p); p.colCur < len(cols) {
			m.sortBy(p, cols[p.colCur])
		}
		return nil
	case "shift+left", "shift+right":
		n := len(m.shownColumns(p))
		if key == "shift+left" {
			p.colCur = max(p.colCur-1, 0)
		} else {
			p.colCur = min(p.colCur+1, max(n-1, 0))
		}
		return nil
	case "w":
		m.hideWide = !m.hideWide
		return nil
	case "ctrl+z":
		p.spec.Faults = !p.spec.Faults
		m.updateView(p)
		p.sel, p.top = 0, 0
		m.refresh()
		return nil
	case "ctrl+\\":
		p.marks, p.lastMark = nil, -1
		return nil
	case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9":
		if p.rkind.GVR.Resource != "" && !p.rkind.Namespaced {
			return nil
		}
		if key == "0" {
			m.setNamespaces(p, nil)
			return nil
		}
		favs := m.favs[p.spec.Context]
		if i := int(key[0] - '1'); i < len(favs) {
			m.setNamespaces(p, []string{favs[i]})
		}
		return nil
	}
	row := m.selectedRow()
	if row == nil {
		return nil
	}
	ref := row.Ref
	g := ref.GVR
	switch key {
	case "space":
		m.toggleMark(p, *row)
	case "ctrl+space", "ctrl+@":
		m.markRange(p)
	case "enter":
		return m.drill(*row)
	case "y":
		return m.push(m.rowDetail(*row, false))
	case "J":
		return m.openOwner(ref)
	case "e":
		return m.startEdit(ref)
	case "ctrl+d":
		m.deleteDialog(p, m.targets(p, ref))
	case "ctrl+k":
		if isPod(g) {
			m.killDialog(m.targets(p, ref))
		}
	case "l", "p":
		if isPod(g) {
			return m.withContainer(ref, "logs", key == "p")
		}
		if key == "l" && hasWorkloadLog(g) {
			return m.openWorkloadLogs(ref)
		}
	case "s":
		switch {
		case isPod(g):
			return m.withContainer(ref, "shell", false)
		case canScale(g):
			m.scalePrompt(ref)
		case isCronJob(g):
			return m.suspendCronJob(ref, !cellIs(p, *row, "Suspend", "True"))
		}
	case "t":
		if isCronJob(g) {
			return m.triggerCronJob(ref)
		}
	case "r":
		switch {
		case canRestart(g):
			m.restartDialog(m.targets(p, ref))
		case isNode(g):
			m.drainDialog(ref)
		}
	case "x":
		switch {
		case isPod(g):
			m.ask(fmt.Sprintf("Evict pod %s in %s?", nsName(ref), ref.Context), func(m *model) tea.Cmd {
				return m.act("evict "+nsName(ref), "evicted "+nsName(ref), func(ctx context.Context, confirm string) (any, error) {
					return nil, m.c.Evict(ctx, ref, confirm)
				}, nil)
			})
		case isSecret(g):
			return m.push(m.rowDetail(*row, true))
		}
	case "c", "u":
		if isNode(g) {
			on := key == "c"
			verb := map[bool]string{true: "cordon", false: "uncordon"}[on]
			return m.act(verb+" "+ref.Name, verb+"ed "+ref.Name, func(ctx context.Context, _ string) (any, error) {
				return nil, m.c.Cordon(ctx, ref.Context, ref.Name, on)
			}, nil)
		}
	case "F":
		if isPod(g) || isService(g) {
			return m.startPortForward(ref, "")
		}
	case "ctrl+l":
		if isReplicaSet(g) {
			rev, _ := cellText(cellByName(p, *row, "Revision"), m.now)
			m.rollbackDialog(ref, rev)
		}
	}
	return nil
}

func (m *model) scalePrompt(ref api.ObjectRef) {
	m.input(fmt.Sprintf("Scale %s %s to replicas:", m.singular(ref.GVR), nsName(ref)), "", func(m *model, text string) tea.Cmd {
		n, err := strconv.Atoi(strings.TrimSpace(text))
		if err != nil || n < 0 {
			m.setMsg(fmt.Sprintf("not a replica count: %q", text), true)
			return nil
		}
		return m.act("scale "+nsName(ref), fmt.Sprintf("scaled %s to %d", nsName(ref), n), func(ctx context.Context, confirm string) (any, error) {
			return nil, m.c.Scale(ctx, ref, n, confirm)
		}, nil)
	})
}

// triggerCronJob and suspendCronJob run the CronJob overview actions from a table row.
func (m *model) triggerCronJob(ref api.ObjectRef) tea.Cmd {
	return m.overviewAction(ref, api.OverviewAction{ID: "trigger", Label: "Trigger"})
}

func (m *model) suspendCronJob(ref api.ObjectRef, suspend bool) tea.Cmd {
	if suspend {
		return m.overviewAction(ref, api.OverviewAction{ID: "suspend", Label: "Suspend"})
	}
	return m.overviewAction(ref, api.OverviewAction{ID: "resume", Label: "Resume"})
}

func (m *model) rollbackDialog(ref api.ObjectRef, revision string) {
	label := fmt.Sprintf("Roll back the deployment of replicaset %s to its template", nsName(ref))
	if revision != "" {
		label += " (revision " + revision + ")"
	}
	m.ask(label+"?", func(m *model) tea.Cmd {
		return m.act("rollback to "+ref.Name, "", func(ctx context.Context, confirm string) (any, error) {
			return m.c.RollbackReplicaSet(ctx, ref, confirm)
		}, func(m *model, res any) tea.Cmd {
			m.setMsg(fmt.Sprintf("rolled back deployment %s to %s", res.(api.ObjectRef).Name, ref.Name), false)
			return nil
		})
	})
}

// cellByName returns the cell of a row in the named column.
func cellByName(p *page, row api.Row, col string) api.Cell {
	if p.status == nil {
		return api.Cell{}
	}
	for i, c := range p.status.Columns {
		if c.Name == col && i < len(row.Cells) {
			return row.Cells[i]
		}
	}
	return api.Cell{}
}

func cellIs(p *page, row api.Row, col, text string) bool {
	return strings.EqualFold(cellByName(p, row, col).Text, text)
}

// sortBy sorts a table by a column. Sorting again by the column in effect
// reverses the order, as in k9s.
func (m *model) sortBy(p *page, col string) {
	if p.status != nil && len(p.status.Columns) > 0 {
		found := false
		for _, c := range p.status.Columns {
			found = found || c.Name == col
		}
		if !found {
			m.setMsg(fmt.Sprintf("%s has no %s column", strings.ToLower(p.title), col), true)
			return
		}
	}
	s := api.SortSpec{Column: col}
	if p.status != nil && p.status.Sort.Column == col {
		s.Desc = !p.status.Sort.Desc
	}
	p.spec.Sort = s
	m.updateView(p)
	m.refresh()
}

func nsName(r api.ObjectRef) string {
	if r.Namespace == "" {
		return r.Name
	}
	return r.Namespace + "/" + r.Name
}

func (m *model) singular(g api.GVR) string {
	if t := m.tab(); t != nil {
		return singular(g, m.kindsFor(t.context))
	}
	return g.Resource
}

// ---- actions ----

// actionMsg carries a core action through its confirmation steps.
type actionMsg struct {
	desc      string
	ok        string
	run       func(ctx context.Context, confirm string) (any, error)
	after     func(m *model, result any) tea.Cmd
	result    any
	err       error
	confirmed bool
}

// act runs a core action in the background. When core reports a protected
// target, the status line asks for the confirmation text core names and the
// action runs again with it.
func (m *model) act(desc, ok string, run func(ctx context.Context, confirm string) (any, error), after func(*model, any) tea.Cmd) tea.Cmd {
	return m.runAction(actionMsg{desc: desc, ok: ok, run: run, after: after}, "")
}

func (m *model) runAction(a actionMsg, confirm string) tea.Cmd {
	parent := m.ctx
	m.setMsg(a.desc+"…", false)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, time.Minute)
		defer cancel()
		a.result, a.err = a.run(ctx, confirm)
		a.confirmed = confirm != ""
		return a
	}
}

func (m *model) onAction(a actionMsg) tea.Cmd {
	if ae := asAPIError(a.err); ae != nil && ae.Kind == api.ErrProtected && !a.confirmed {
		m.protectedPrompt(ae, func(m *model, confirm string) tea.Cmd { return m.runAction(a, confirm) }, nil)
		return nil
	}
	if a.err != nil {
		m.setMsg(a.desc+" failed: "+oneLine(a.err.Error()), true)
		return nil
	}
	if a.ok != "" {
		m.setMsg(a.ok, false)
	}
	if a.after != nil {
		return a.after(m, a.result)
	}
	return nil
}

// protectedPrompt asks for the text core requires before a destructive action on a protected target.
func (m *model) protectedPrompt(ae *api.Error, retry func(m *model, confirm string) tea.Cmd, cancel func(m *model) tea.Cmd) {
	m.input(sgr(oneLine(ae.Message), red)+":", "", func(m *model, text string) tea.Cmd {
		if text == "" {
			m.setMsg("cancelled", false)
			if cancel != nil {
				return cancel(m)
			}
			return nil
		}
		if ae.Detail != "" && text != ae.Detail {
			m.setMsg(fmt.Sprintf("confirmation %q does not match %q; nothing was changed", text, ae.Detail), true)
			if cancel != nil {
				return cancel(m)
			}
			return nil
		}
		return retry(m, text)
	})
	m.prompt.onCancel = cancel
}

// ---- drill-down ----

type drillMsg struct {
	t   *tab
	p   *page
	err error
}

func (m *model) drill(row api.Row) tea.Cmd {
	ref := row.Ref
	g := ref.GVR
	t := m.tab()
	if isPod(g) {
		return m.push(&page{kind: pageContainers, ref: ref, title: "Containers"})
	}
	if drillKind(g) == "" {
		return m.push(m.rowDetail(row, false))
	}
	switch {
	case isNamespace(g):
		p := m.newTable(ref.Context, gvrPods, []string{ref.Name})
		p.crumb = "ns/" + ref.Name
		m.noteNamespaces(ref.Context, []string{ref.Name})
		return m.push(p)
	case isNode(g):
		p := m.newTable(ref.Context, gvrPods, nil)
		p.spec.FieldSelector = "spec.nodeName=" + ref.Name
		p.crumb = "node/" + ref.Name
		return m.push(p)
	}
	parent := m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		det, err := m.c.Get(ctx, ref)
		if err != nil {
			return drillMsg{err: err}
		}
		p, err := m.drillPage(ref, det)
		return drillMsg{t: t, p: p, err: err}
	}
}

// drillPage builds the child view of a workload, service, or cron job.
func (m *model) drillPage(ref api.ObjectRef, det *api.Detail) (*page, error) {
	crumb := strings.TrimSuffix(ref.GVR.Resource, "s") + "/" + ref.Name
	if isCronJob(ref.GVR) {
		p := m.newTable(ref.Context, gvrJobs, []string{ref.Namespace})
		p.spec.OwnerUID = det.UID
		p.crumb = crumb
		return p, nil
	}
	if det.Selector == "" {
		return nil, fmt.Errorf("%s has no selector", crumb)
	}
	p := m.newTable(ref.Context, gvrPods, []string{ref.Namespace})
	p.baseSel = det.Selector
	p.spec.LabelSelector = det.Selector
	p.crumb = crumb
	return p, nil
}

func (m *model) onDrill(d drillMsg) tea.Cmd {
	if d.err != nil {
		m.errMsg(d.err)
		return nil
	}
	if m.tab() != d.t {
		return nil
	}
	return m.push(d.p)
}

// ---- owner ----

type ownerMsg struct {
	t     *tab
	owner *api.OwnerRef
	of    api.ObjectRef
	err   error
}

// openOwner opens the detail of the controlling owner of an object, as
// shift-j does in k9s.
func (m *model) openOwner(ref api.ObjectRef) tea.Cmd {
	t := m.tab()
	parent := m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		det, err := m.c.Get(ctx, ref)
		if err != nil {
			return ownerMsg{err: err}
		}
		return ownerMsg{t: t, owner: controllerOf(det.Owners), of: ref}
	}
}

// controllerOf returns the controlling owner, else the first owner.
func controllerOf(owners []api.OwnerRef) *api.OwnerRef {
	for i := range owners {
		if owners[i].Controller {
			return &owners[i]
		}
	}
	if len(owners) > 0 {
		return &owners[0]
	}
	return nil
}

func (m *model) onOwner(msg ownerMsg) tea.Cmd {
	switch {
	case msg.err != nil:
		m.errMsg(msg.err)
		return nil
	case m.tab() != msg.t:
		return nil
	case msg.owner == nil:
		m.setMsg(nsName(msg.of)+" has no owner", true)
		return nil
	case !msg.owner.Resolved:
		m.setMsg(fmt.Sprintf("owner %s %s is a kind the cluster does not serve", msg.owner.Kind, msg.owner.Ref.Name), true)
		return nil
	}
	return m.push(newDetail(msg.owner.Ref, false))
}

// ---- containers ----

type containersMsg struct {
	ref        api.ObjectRef
	purpose    string
	previous   bool
	containers []string
	err        error
}

// withContainer looks up the containers of a pod and continues with the
// chosen one, prompting when the pod has several.
func (m *model) withContainer(ref api.ObjectRef, purpose string, previous bool) tea.Cmd {
	parent := m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		det, err := m.c.Get(ctx, ref)
		if err != nil {
			return containersMsg{err: err}
		}
		return containersMsg{ref: ref, purpose: purpose, previous: previous, containers: det.Containers}
	}
}

const allContainersItem = "(all containers)"

func (m *model) onContainers(msg containersMsg) tea.Cmd {
	if msg.err != nil {
		m.errMsg(msg.err)
		return nil
	}
	next := func(m *model, container string) tea.Cmd {
		switch msg.purpose {
		case "logs":
			return m.openLogs(msg.ref, container, msg.previous)
		case "shell":
			return m.startShell(msg.ref, container, false)
		}
		return nil
	}
	if len(msg.containers) <= 1 {
		c := ""
		if len(msg.containers) == 1 {
			c = msg.containers[0]
		}
		return next(m, c)
	}
	items := slices.Clone(msg.containers)
	if msg.purpose == "logs" && !msg.previous {
		items = append(items, allContainersItem)
	}
	m.ov = &overlay{kind: ovPicker, title: "Container of " + msg.ref.Name, items: items, onPick: func(m *model, i int) tea.Cmd {
		return next(m, items[i])
	}}
	return nil
}

// openLogs pushes a log viewer for one container, or for all containers
// merged when container is allContainersItem.
func (m *model) openLogs(ref api.ObjectRef, container string, previous bool) tea.Cmd {
	l := &logView{container: container, previous: previous, follow: !previous}
	if container == allContainersItem {
		l.container, l.all = "", true
	}
	return m.push(&page{kind: pageLogs, ref: ref, title: "Logs", log: l})
}

// openWorkloadLogs pushes a log viewer for the merged log of every pod of a workload.
func (m *model) openWorkloadLogs(ref api.ObjectRef) tea.Cmd {
	l := &logView{workload: true, follow: true}
	return m.push(&page{kind: pageLogs, ref: ref, title: "Logs", log: l})
}
