package tui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

type pageKind int

const (
	pageTable pageKind = iota
	pageYAML
	pageLogs
	pageContainers
)

// page is one level of a tab's view stack: a table, an object detail, a
// pod's container list, or a log viewer.
type page struct {
	kind  pageKind
	title string
	crumb string

	// Table pages.
	spec    api.ViewSpec
	rkind   api.ResourceKind
	id      api.ViewID
	openErr string
	status  *api.ViewStatus
	win     api.Window
	sel     int
	top     int
	// baseSel is the label selector of a drill-down; userSel is the one set
	// with /-l. The view's selector joins both.
	baseSel string
	userSel string
	// filter is the filter text as typed; spec.Search is derived from it.
	filter string
	// marks holds the marked rows by key; lastMark is the row index of the last mark.
	marks    map[string]api.ObjectRef
	lastMark int
	// colCur is the column cursor for shift-o, as an index into the shown columns.
	colCur int

	// Detail and container pages.
	ref      api.ObjectRef
	detailID api.DetailID
	// detailSeq is the Seq of the last detail event applied; older events are ignored.
	detailSeq uint64
	detail    *api.Detail
	derr      *api.Error
	scroll    int
	extras    *detailExtras
	// known holds the fields of the table row a detail page was opened from,
	// and knownKind the row's kind, shown until the full object arrives.
	known     []knownField
	knownKind string

	// Log pages.
	log *logView
}

// tab is a (cluster, view stack) pair. Only the top page holds open core resources.
type tab struct {
	context string
	stack   []*page
}

func (t *tab) top() *page { return t.stack[len(t.stack)-1] }

// root is the first table page, whose kind names the tab.
func (t *tab) root() *page { return t.stack[0] }

type overlayKind int

const (
	ovNone overlayKind = iota
	ovContexts
	ovPortForwards
	ovHelp
	ovDrain
	ovPicker
	ovForm
	ovLogSources
)

type overlay struct {
	kind   overlayKind
	sel    int
	newTab bool // ovContexts: Enter always opens a new tab
	title  string
	items  []string
	onPick func(m *model, i int) tea.Cmd
	form   *form
	src    *sourcePicker // ovLogSources
}

type promptKind int

const (
	promptCommand promptKind = iota
	promptFilter
	promptConfirm
	promptText
)

// prompt is the input on the status line: the command line, the filter, or a question.
type prompt struct {
	kind     promptKind
	label    string
	text     string
	onSubmit func(m *model, text string) tea.Cmd
	onCancel func(m *model) tea.Cmd
	onChange func(m *model, text string)
	// hist is the history that up and down browse; hpos is the position in
	// it, len(*hist) while editing new text, which draft keeps.
	hist  *[]string
	hpos  int
	draft string
}

type coreEventMsg struct{ ev api.Event }
type tickMsg time.Time
type resourcesMsg struct {
	context string
	kinds   []api.ResourceKind
}
type messageMsg struct {
	text string
	err  error
}

type model struct {
	c         *core.Core
	opts      Options
	log       *slog.Logger
	ctx       context.Context
	statePath string
	w, h      int
	now       time.Time

	contexts  []api.ContextInfo
	resources map[string][]api.ResourceKind
	cfg       api.Config

	tabs   []*tab
	active int

	ov     *overlay
	prompt *prompt

	msg    string
	msgErr bool
	msgAt  time.Time

	pfs       []api.PortForwardStatus
	announce  map[api.PortForwardID]bool
	drain     *api.DrainStatus
	panicked  *string
	quitting  bool
	stateDirt bool

	// favs maps a context to its most recently used namespaces, newest first.
	favs       map[string][]string
	cmdHist    []string
	filterHist []string
	// hideWide hides the columns marked Wide; they show by default.
	hideWide bool
}

const maxFavorites = 9
const maxHistory = 100

func (m *model) setMsg(text string, isErr bool) {
	m.msg, m.msgErr, m.msgAt = text, isErr, m.now
	if isErr {
		m.log.Warn("message", "text", text)
	}
}

func (m *model) errMsg(err error) {
	if err == nil {
		return
	}
	m.setMsg(oneLine(err.Error()), true)
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\n", " | ")
	return s
}

func (m *model) tab() *tab {
	if m.active < 0 || m.active >= len(m.tabs) {
		return nil
	}
	return m.tabs[m.active]
}

func (m *model) page() *page {
	if t := m.tab(); t != nil {
		return t.top()
	}
	return nil
}

func (m *model) contextInfo(name string) api.ContextInfo {
	for _, c := range m.contexts {
		if c.Name == name {
			return c
		}
	}
	return api.ContextInfo{Name: name, State: api.ClusterIdle}
}

// shortName is the short name of a context for the tab bar.
func (m *model) shortName(name string) string {
	if s := m.contextInfo(name).Short; s != "" {
		return s
	}
	return name
}

func (m *model) hasContext(name string) bool {
	for _, c := range m.contexts {
		if c.Name == name {
			return true
		}
	}
	return false
}

// catch logs a panic with its stack to the log file and panics again, so
// Bubble Tea restores the terminal and Run reports the log path.
func (m *model) catch() {
	if r := recover(); r != nil {
		stack := string(debug.Stack())
		m.log.Error("panic", "value", fmt.Sprint(r), "stack", stack)
		s := fmt.Sprintf("%v\n%s", r, stack)
		m.panicked = &s
		panic(r)
	}
}

func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{tick()}
	seen := map[string]bool{}
	for _, t := range m.tabs {
		if !seen[t.context] {
			seen[t.context] = true
			cmds = append(cmds, m.loadResources(t.context))
		}
		if p := t.top(); p.kind == pageYAML {
			cmds = append(cmds, m.detailExtrasCmd(p))
		}
	}
	return tea.Batch(cmds...)
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m *model) loadResources(name string) tea.Cmd {
	c := m.c
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		defer cancel()
		kinds, err := c.Resources(ctx, name)
		if err != nil {
			return nil
		}
		return resourcesMsg{context: name, kinds: kinds}
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	defer m.catch()
	cmd := m.update(msg)
	if p := m.page(); p != nil && p.kind == pageYAML {
		m.layoutDetail(p)
	}
	if m.stateDirt {
		m.stateDirt = false
		m.save()
	}
	return m, cmd
}

func (m *model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.refresh()
		return nil
	case tickMsg:
		m.now = time.Time(msg)
		return tick()
	case coreEventMsg:
		return m.onEvent(msg.ev)
	case resourcesMsg:
		m.setResources(msg.context, msg.kinds)
		return nil
	case messageMsg:
		if msg.err != nil {
			m.errMsg(msg.err)
		} else if msg.text != "" {
			m.setMsg(msg.text, false)
		}
		return nil
	case actionMsg:
		return m.onAction(msg)
	case bulkMsg:
		return m.onBulk(msg)
	case drillMsg:
		return m.onDrill(msg)
	case editMsg:
		return m.onEdit(msg)
	case editDoneMsg:
		return m.onEditDone(msg)
	case applyMsg:
		return m.onApply(msg)
	case pagerMsg:
		return m.onPager(msg)
	case execDoneMsg:
		m.onExecDone(msg)
		return nil
	case pfPrefillMsg:
		return m.onPFPrefill(msg)
	case containersMsg:
		return m.onContainers(msg)
	case extrasMsg:
		m.onExtras(msg)
		return nil
	case revealMsg:
		m.onReveal(msg)
		return nil
	case ownerMsg:
		return m.onOwner(msg)
	case tea.PasteMsg:
		if m.prompt != nil {
			m.prompt.text += clean(msg.Content)
			if m.prompt.onChange != nil {
				m.prompt.onChange(m, m.prompt.text)
			}
		}
		return nil
	case tea.MouseWheelMsg:
		d := 3
		if msg.Button == tea.MouseWheelUp {
			d = -3
		} else if msg.Button != tea.MouseWheelDown {
			return nil
		}
		return m.scroll(d)
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			m.click(msg.X, msg.Y)
		}
		return nil
	case tea.KeyPressMsg:
		return m.onKey(msg)
	}
	return nil
}

func (m *model) setResources(name string, kinds []api.ResourceKind) {
	m.resources[name] = kinds
	for _, t := range m.tabs {
		if t.context != name {
			continue
		}
		for _, p := range t.stack {
			if p.kind == pageTable && p.rkind.GVR.Resource == "" {
				if k, ok := resolveKind(kinds, p.spec.GVR.Resource); ok && (p.spec.GVR.Version == "" || k.GVR == p.spec.GVR) {
					p.rkind = k
					if p.title == "" || p.title == p.spec.GVR.Resource {
						p.title = kindLabel(k.GVR, k.Kind)
					}
				}
			}
		}
	}
}

func (m *model) onEvent(ev api.Event) tea.Cmd {
	switch ev.Type {
	case api.EvContexts:
		m.contexts = ev.Contexts
	case api.EvContext:
		ci := *ev.Context
		found := false
		for i := range m.contexts {
			if m.contexts[i].Name == ci.Name {
				m.contexts[i] = ci
				found = true
			}
		}
		if !found {
			m.contexts = append(m.contexts, ci)
			slices.SortFunc(m.contexts, func(a, b api.ContextInfo) int { return strings.Compare(a.Name, b.Name) })
		}
	case api.EvResources:
		m.setResources(ev.Resources.Context, ev.Resources.Resources)
	case api.EvViewStatus:
		st := *ev.ViewStatus
		for _, t := range m.tabs {
			p := t.top()
			if p.kind == pageTable && p.id == st.ID && p.setStatus(st) {
				if t == m.tab() {
					m.refresh()
				}
			}
			if p.kind == pageYAML {
				m.subviewChanged(p, st.ID)
			}
		}
	case api.EvViewChanged:
		if p := m.page(); p != nil && p.kind == pageTable && p.id == ev.ViewChanged.ID {
			m.refresh()
		}
		for _, t := range m.tabs {
			if p := t.top(); p.kind == pageYAML {
				m.subviewChanged(p, ev.ViewChanged.ID)
			}
		}
	case api.EvDetail:
		var cmds []tea.Cmd
		for _, t := range m.tabs {
			p := t.top()
			if (p.kind != pageYAML && p.kind != pageContainers) || p.detailID != ev.Detail.ID || ev.Detail.Seq <= p.detailSeq {
				continue
			}
			p.detailSeq = ev.Detail.Seq
			d := ev.Detail.Detail
			switch {
			case d == nil:
			case d.Deleted && p.detail != nil:
				// A deleted object stays on screen with a deleted marker.
				cp := *p.detail
				cp.Deleted = true
				p.detail = &cp
			default:
				p.detail = d
			}
			p.derr = ev.Detail.Error
			if p.detail != nil && !p.detail.Deleted {
				p.derr = nil
			}
			if p.kind == pageYAML {
				cmds = append(cmds, m.detailExtrasCmd(p))
			}
		}
		return tea.Batch(cmds...)
	case api.EvConfig:
		m.cfg = ev.Config.Config
		if ev.Config.Error != nil {
			m.setMsg("config: "+oneLine(ev.Config.Error.Message)+" (the last valid config stays in effect)", true)
		} else {
			m.setMsg("config reloaded from "+ev.Config.Path, false)
		}
	case api.EvLogStatus:
		m.onLogStatus(*ev.LogStatus)
	case api.EvPortForward:
		m.onPortForward(*ev.PortForward)
	case api.EvDrain:
		d := *ev.Drain
		if m.drain != nil && m.drain.ID == d.ID {
			m.drain = &d
			if d.Done {
				if d.Error != nil {
					m.setMsg("drain of "+d.Node+" failed: "+oneLine(d.Error.Message), true)
				} else {
					m.setMsg("drained node "+d.Node, false)
				}
			}
		}
	case api.EvNotice:
		n := ev.Notice
		m.setMsg(oneLine(n.Message+" "+n.Detail), n.Level != "info")
	}
	return nil
}

// ---- tabs and pages ----

func (m *model) kindsFor(ctx string) []api.ResourceKind { return m.resources[ctx] }

// newTable builds a table page for a kind name or GVR on a context.
func (m *model) newTable(ctxName string, gvr api.GVR, nss []string) *page {
	p := &page{kind: pageTable, spec: api.ViewSpec{Context: ctxName, GVR: gvr, Namespaces: nss}, lastMark: -1}
	if k, ok := m.lookupKind(ctxName, gvr); ok {
		p.rkind = k
		p.spec.GVR = k.GVR
		p.title = kindLabel(k.GVR, k.Kind)
	} else {
		p.title = kindLabel(gvr, "")
	}
	return p
}

func (m *model) lookupKind(ctxName string, gvr api.GVR) (api.ResourceKind, bool) {
	kinds := m.kindsFor(ctxName)
	for _, k := range kinds {
		if k.GVR == gvr {
			return k, true
		}
	}
	if gvr.Version == "" {
		name := gvr.Resource
		if gvr.Group != "" {
			name += "." + gvr.Group
		}
		return resolveKind(kinds, name)
	}
	return api.ResourceKind{}, false
}

// activate opens the core resources of a page.
func (m *model) activate(p *page) {
	switch p.kind {
	case pageTable:
		p.status, p.openErr = nil, ""
		p.win = api.Window{}
		id, err := m.c.OpenView(p.spec)
		if err != nil {
			p.openErr = err.Error()
			return
		}
		p.id = id
		if st, err := m.c.ViewStatus(id); err == nil {
			p.setStatus(st)
		}
	case pageYAML, pageContainers:
		if p.kind == pageYAML {
			p.extras = newExtras(p.extras)
		}
		id, err := m.c.OpenDetail(p.ref)
		if err != nil {
			p.derr = &api.Error{Kind: api.ErrInternal, Message: err.Error()}
			return
		}
		p.detailID = id
		if ev := m.c.DetailSnapshot(id); ev != nil && ev.Seq > p.detailSeq {
			p.detail, p.derr, p.detailSeq = ev.Detail, ev.Error, ev.Seq
		}
	case pageLogs:
		m.openLog(p)
	}
}

// deactivate releases the core resources of a page and keeps its position.
func (m *model) deactivate(p *page) {
	switch p.kind {
	case pageTable:
		if p.id != "" {
			m.c.CloseView(p.id)
			p.id = ""
		}
	case pageYAML, pageContainers:
		if p.detailID != "" {
			m.c.CloseDetail(p.detailID)
			p.detailID = ""
		}
		if p.extras != nil {
			m.closeSubviews(p)
		}
	case pageLogs:
		m.closeLog(p)
	}
}

func (m *model) openTab(ctxName string, p *page) {
	t := &tab{context: ctxName, stack: []*page{p}}
	m.tabs = append(m.tabs, t)
	m.active = len(m.tabs) - 1
	m.activate(p)
	m.refresh()
	m.stateDirt = true
}

func (m *model) closeTab(i int) {
	if i < 0 || i >= len(m.tabs) {
		return
	}
	m.deactivate(m.tabs[i].top())
	m.tabs = slices.Delete(m.tabs, i, i+1)
	if m.active >= len(m.tabs) {
		m.active = len(m.tabs) - 1
	}
	m.stateDirt = true
	if len(m.tabs) == 0 {
		m.ov = &overlay{kind: ovContexts}
		return
	}
	m.refresh()
}

// push opens a page on top of the active tab. A detail page returns the
// command that loads its extra sections.
func (m *model) push(p *page) tea.Cmd {
	t := m.tab()
	if t == nil {
		return nil
	}
	m.deactivate(t.top())
	t.stack = append(t.stack, p)
	m.activate(p)
	m.refresh()
	if p.kind == pageTable {
		m.stateDirt = true
	}
	if p.kind == pageYAML {
		return m.detailExtrasCmd(p)
	}
	return nil
}

func (m *model) pop() tea.Cmd {
	t := m.tab()
	if t == nil || len(t.stack) < 2 {
		return nil
	}
	old := t.top()
	m.deactivate(old)
	t.stack = t.stack[:len(t.stack)-1]
	p := t.top()
	m.activate(p)
	m.refresh()
	if old.kind == pageTable {
		m.stateDirt = true
	}
	if p.kind == pageYAML {
		return m.detailExtrasCmd(p)
	}
	return nil
}

// replaceRoot replaces a tab's whole stack with one table page, as a kind command does.
func (m *model) replaceRoot(p *page) {
	t := m.tab()
	if t == nil {
		return
	}
	m.deactivate(t.top())
	t.stack = []*page{p}
	m.activate(p)
	m.refresh()
	m.stateDirt = true
}

// focusOrOpen focuses the first tab on a context, or opens one on its Pods.
func (m *model) focusOrOpen(ctxName string, newTab bool) tea.Cmd {
	if !m.hasContext(ctxName) {
		m.setMsg(fmt.Sprintf("context %q not found in kubeconfig", ctxName), true)
		return nil
	}
	m.ov = nil
	if !newTab {
		for i, t := range m.tabs {
			if t.context == ctxName {
				m.switchTab(i)
				return nil
			}
		}
	}
	m.openTab(ctxName, m.newTable(ctxName, gvrPods, nil))
	return m.loadResources(ctxName)
}

func (m *model) switchTab(i int) {
	if i < 0 || i >= len(m.tabs) || i == m.active {
		return
	}
	m.active = i
	m.stateDirt = true
	m.refresh()
}

func (m *model) save() {
	st := savedState{Active: m.active, Favorites: m.favs, CommandHistory: m.cmdHist, FilterHistory: m.filterHist}
	for _, t := range m.tabs {
		st.Tabs = append(st.Tabs, savedTab{Context: t.context, Pages: tablePages(t)})
	}
	if err := saveState(m.statePath, st); err != nil {
		m.log.Warn("saving tabs", "err", err)
	}
}

func tablePages(t *tab) []savedPage {
	var out []savedPage
	for _, p := range t.stack {
		if p.kind != pageTable {
			continue
		}
		out = append(out, savedPage{
			GVR: p.spec.GVR, Title: p.title, Crumb: p.crumb, Namespaces: p.spec.Namespaces,
			LabelSelector: p.baseSel, UserSelector: p.userSel, FieldSelector: p.spec.FieldSelector,
			OwnerUID: p.spec.OwnerUID, Search: p.filter,
		})
	}
	return out
}

// restore rebuilds tabs from the saved state. Only the top page of each tab opens.
func (m *model) restore(st savedState) {
	m.favs = st.Favorites
	if m.favs == nil {
		m.favs = map[string][]string{}
	}
	m.cmdHist, m.filterHist = st.CommandHistory, st.FilterHistory
	for _, s := range st.Tabs {
		if !m.hasContext(s.Context) {
			m.setMsg(fmt.Sprintf("saved tab for context %q dropped: not in kubeconfig", s.Context), true)
			continue
		}
		t := &tab{context: s.Context}
		for _, sp := range s.Pages {
			p := m.newTable(s.Context, sp.GVR, sp.Namespaces)
			if sp.Title != "" {
				p.title = sp.Title
			}
			p.crumb = sp.Crumb
			p.baseSel, p.userSel = sp.LabelSelector, sp.UserSelector
			p.spec.LabelSelector = joinSelectors(p.baseSel, p.userSel)
			p.spec.FieldSelector, p.spec.OwnerUID = sp.FieldSelector, sp.OwnerUID
			p.filter = sp.Search
			p.spec.Search = parseFilter(sp.Search)
			t.stack = append(t.stack, p)
		}
		if len(t.stack) == 0 {
			continue
		}
		m.tabs = append(m.tabs, t)
	}
	m.active = min(max(st.Active, 0), len(m.tabs)-1)
	for _, t := range m.tabs {
		m.activate(t.top())
	}
}

// ---- table window ----

// tableRows is the number of rows the table of p can show.
func (m *model) tableRows(p *page) int {
	n := m.h - 4
	if m.banner(p) != "" {
		n--
	}
	return max(n, 1)
}

// refresh re-reads the visible window of the active table page.
func (m *model) refresh() {
	p := m.page()
	if p == nil || p.kind != pageTable || p.id == "" {
		if p != nil && p.kind == pageLogs {
			m.readLog(p)
		}
		return
	}
	n := m.tableRows(p)
	total := p.win.Total
	if w, err := m.c.Window(p.id, 0, 0); err == nil {
		total = w.Total
	}
	if p.status != nil && p.status.State != api.ViewLoading && p.status.State != api.ViewConnecting && p.status.State != api.ViewAuthWaiting {
		p.sel = min(p.sel, max(total-1, 0))
	}
	if p.sel < p.top {
		p.top = p.sel
	}
	if p.sel >= p.top+n {
		p.top = p.sel - n + 1
	}
	p.top = max(0, min(p.top, max(total-n, 0)))
	w, err := m.c.Window(p.id, p.top, n)
	if err != nil {
		return
	}
	p.win = w
}

func (m *model) selectedRow() *api.Row {
	p := m.page()
	if p == nil || p.kind != pageTable {
		return nil
	}
	i := p.sel - p.win.Offset
	if i < 0 || i >= len(p.win.Rows) {
		return nil
	}
	r := p.win.Rows[i]
	return &r
}

func (m *model) move(d int) {
	p := m.page()
	if p == nil {
		return
	}
	switch p.kind {
	case pageTable:
		p.sel = max(0, min(p.sel+d, p.win.Total-1))
		m.refresh()
	case pageYAML:
		m.detailMove(p, d)
	case pageContainers:
		p.sel = max(0, min(p.sel+d, len(podContainers(p.detail))-1))
	case pageLogs:
		m.logScroll(p, d)
	}
}

func (m *model) scroll(d int) tea.Cmd {
	if m.ov != nil {
		m.ov.sel = max(0, m.ov.sel+d)
		return nil
	}
	m.move(d)
	return nil
}

func (m *model) click(x, y int) {
	if m.ov != nil {
		if i := y - 3; i >= 0 {
			m.ov.sel = i
		}
		return
	}
	p := m.page()
	if p == nil || p.kind != pageTable {
		return
	}
	first := 3
	if m.banner(p) != "" {
		first++
	}
	i := p.top + y - first
	if y >= first && i < p.win.Total {
		p.sel = i
		m.refresh()
	}
}

// ---- keys ----

func (m *model) onKey(k tea.KeyPressMsg) tea.Cmd {
	if m.prompt != nil {
		return m.promptKey(k)
	}
	if m.ov != nil && m.ov.kind == ovForm {
		return m.formKey(k)
	}
	key := k.String()
	if m.ov != nil {
		if cmd, ok := m.overlayKey(key); ok {
			return cmd
		}
	}
	// Keys that work on every page.
	switch key {
	case ":":
		m.openCommand()
		return nil
	case "?":
		m.ov = &overlay{kind: ovHelp}
		return nil
	case "ctrl+c":
		return m.quit()
	case "ctrl+t":
		m.ov = &overlay{kind: ovContexts, newTab: true}
		return nil
	case "ctrl+w":
		m.closeTab(m.active)
		return nil
	case "[":
		if len(m.tabs) > 0 {
			m.switchTab((m.active + len(m.tabs) - 1) % len(m.tabs))
		}
		return nil
	case "]":
		if len(m.tabs) > 0 {
			m.switchTab((m.active + 1) % len(m.tabs))
		}
		return nil
	case "ctrl+r":
		if t := m.tab(); t != nil {
			m.c.RetryNow(t.context)
			m.setMsg("retrying "+t.context, false)
		}
		return nil
	}
	// Tab jumps use alt, as in k9s; the plain digits select namespace favourites.
	if d, ok := strings.CutPrefix(key, "alt+"); ok && len(d) == 1 && d[0] >= '1' && d[0] <= '9' {
		m.switchTab(int(d[0] - '1'))
		return nil
	}
	p := m.page()
	if p == nil {
		return nil
	}
	switch p.kind {
	case pageLogs:
		if cmd, ok := m.logKey(p, key); ok {
			return cmd
		}
	case pageYAML:
		if cmd, ok := m.detailKey(p, key); ok {
			return cmd
		}
	case pageContainers:
		if cmd, ok := m.containersKey(p, key); ok {
			return cmd
		}
	}
	switch key {
	case "j", "down":
		m.move(1)
	case "k", "up":
		m.move(-1)
	case "g", "home":
		m.move(-1 << 30)
	case "G", "end":
		m.move(1 << 30)
	case "ctrl+f", "pgdown":
		m.move(m.h - 5)
	case "ctrl+b", "pgup":
		m.move(-(m.h - 5))
	case "esc":
		return m.back()
	}
	if p.kind == pageTable {
		return m.tableKey(p, key)
	}
	return nil
}

// back clears the filter, cancels a waiting login, or pops the view stack.
func (m *model) back() tea.Cmd {
	t := m.tab()
	if t == nil {
		return nil
	}
	p := t.top()
	if p.kind == pageTable && p.filter != "" {
		m.setFilter(p, "")
		return nil
	}
	if p.kind == pageTable && p.userSel != "" {
		m.setUserSelector(p, "")
		return nil
	}
	if p.kind == pageTable && m.contextInfo(t.context).State == api.ClusterAuthWaiting && !m.showsRows(p) {
		m.c.CancelAuth(t.context)
		m.setMsg("login cancelled", false)
		return nil
	}
	return m.pop()
}

func (m *model) quit() tea.Cmd {
	m.quitting = true
	m.save()
	return tea.Quit
}

// parseFilter turns filter text into a search: a case-insensitive regex,
// inverted when the text starts with "!".
func parseFilter(text string) api.SearchSpec {
	if rest, ok := strings.CutPrefix(text, "!"); ok {
		if rest == "" {
			return api.SearchSpec{}
		}
		return api.SearchSpec{Query: rest, Regex: true, Inverse: true}
	}
	if strings.HasPrefix(text, "-l") {
		return api.SearchSpec{}
	}
	return api.SearchSpec{Query: text, Regex: true}
}

func joinSelectors(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "," + b
}

func (m *model) updateView(p *page) bool {
	if p.id != "" {
		if err := m.c.UpdateView(p.id, p.spec); err != nil {
			m.errMsg(err)
			return false
		}
	}
	return true
}

// setFilter applies filter text to a table. An invalid regex keeps the
// previous filter in effect and says why.
func (m *model) setFilter(p *page, text string) {
	old := p.spec.Search
	p.spec.Search = parseFilter(text)
	if !m.updateView(p) {
		p.spec.Search = old
		return
	}
	p.filter = text
	p.sel, p.top = 0, 0
	m.refresh()
	m.stateDirt = true
}

// setUserSelector sets the label selector typed with /-l, joined with the drill-down selector.
func (m *model) setUserSelector(p *page, sel string) {
	old := p.spec.LabelSelector
	p.spec.LabelSelector = joinSelectors(p.baseSel, sel)
	if !m.updateView(p) {
		p.spec.LabelSelector = old
		return
	}
	p.userSel = sel
	p.sel, p.top = 0, 0
	m.refresh()
	m.stateDirt = true
}

func (m *model) setNamespaces(p *page, nss []string) {
	p.spec.Namespaces = nss
	m.updateView(p)
	m.noteNamespaces(p.spec.Context, nss)
	p.sel, p.top = 0, 0
	m.refresh()
	m.stateDirt = true
}

// noteNamespaces adds a single namespace to the context's favourites, as
// k9s does: a new namespace goes first and the oldest drops after nine.
func (m *model) noteNamespaces(ctx string, nss []string) {
	if len(nss) != 1 || nss[0] == "" {
		return
	}
	favs := m.favs[ctx]
	if slices.Contains(favs, nss[0]) {
		return
	}
	favs = append([]string{nss[0]}, favs...)
	if len(favs) > maxFavorites {
		favs = favs[:maxFavorites]
	}
	m.favs[ctx] = favs
	m.stateDirt = true
}

// ---- prompts ----

func (m *model) promptKey(k tea.KeyPressMsg) tea.Cmd {
	p := m.prompt
	key := k.String()
	if p.kind == promptConfirm {
		m.prompt = nil
		if key == "y" || key == "Y" {
			return p.onSubmit(m, "y")
		}
		m.setMsg("cancelled", false)
		if p.onCancel != nil {
			return p.onCancel(m)
		}
		return nil
	}
	switch key {
	case "esc", "ctrl+c":
		m.prompt = nil
		if p.onCancel != nil {
			return p.onCancel(m)
		}
		return nil
	case "enter":
		m.prompt = nil
		if p.hist != nil && strings.TrimSpace(p.text) != "" {
			h := slices.DeleteFunc(*p.hist, func(s string) bool { return s == p.text })
			h = append(h, p.text)
			if len(h) > maxHistory {
				h = h[len(h)-maxHistory:]
			}
			*p.hist = h
			m.stateDirt = true
		}
		return p.onSubmit(m, p.text)
	case "up", "down":
		if p.hist == nil || len(*p.hist) == 0 {
			return nil
		}
		h := *p.hist
		if p.hpos == len(h) {
			p.draft = p.text
		}
		if key == "up" {
			p.hpos = max(p.hpos-1, 0)
		} else {
			p.hpos = min(p.hpos+1, len(h))
		}
		if p.hpos == len(h) {
			p.text = p.draft
		} else {
			p.text = h[p.hpos]
		}
	case "backspace", "ctrl+h":
		if p.text == "" {
			if p.kind == promptCommand || p.kind == promptFilter {
				m.prompt = nil
				if p.onCancel != nil {
					return p.onCancel(m)
				}
			}
			return nil
		}
		r := []rune(p.text)
		p.text = string(r[:len(r)-1])
	case "ctrl+u":
		p.text = ""
	case "ctrl+w":
		t := strings.TrimRight(p.text, " ")
		if i := strings.LastIndex(t, " "); i >= 0 {
			p.text = t[:i+1]
		} else {
			p.text = ""
		}
	case "tab":
		if p.kind == promptCommand {
			p.text = m.complete(p.text)
		}
		return nil
	default:
		if k.Text == "" {
			return nil
		}
		p.text += k.Text
	}
	if p.onChange != nil {
		p.onChange(m, p.text)
	}
	return nil
}

func (m *model) ask(label string, onYes func(m *model) tea.Cmd) {
	m.prompt = &prompt{kind: promptConfirm, label: label + " [y/N]", onSubmit: func(m *model, _ string) tea.Cmd { return onYes(m) }}
}

func (m *model) input(label, initial string, onSubmit func(m *model, text string) tea.Cmd) {
	m.prompt = &prompt{kind: promptText, label: label, text: initial, onSubmit: onSubmit}
}

// openFilter opens the table filter: a regex applied while typing, "!" for
// rows that do not match, and "-l <selector>" for a label selector applied
// on Enter.
func (m *model) openFilter() {
	p := m.page()
	if p == nil || p.kind != pageTable {
		return
	}
	initial := p.filter
	if initial == "" && p.userSel != "" {
		initial = "-l " + p.userSel
	}
	m.prompt = &prompt{
		kind: promptFilter, label: "/", text: initial, hist: &m.filterHist, hpos: len(m.filterHist),
		onChange: func(m *model, text string) {
			if !strings.HasPrefix(text, "-l") {
				m.setFilter(p, text)
			}
		},
		onSubmit: func(m *model, text string) tea.Cmd {
			if sel, ok := strings.CutPrefix(text, "-l"); ok {
				m.setFilter(p, "")
				m.setUserSelector(p, strings.TrimSpace(sel))
			}
			return nil
		},
		onCancel: func(m *model) tea.Cmd { m.setFilter(p, ""); return nil },
	}
}

// ---- errors ----

func asAPIError(err error) *api.Error {
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae
	}
	return nil
}

// contextHighlight returns the colour of a whole-cluster highlight rule for a context.
func (m *model) contextHighlight(name string) string {
	for _, r := range m.cfg.Highlight {
		if ok, _ := path.Match(r.Context, name); ok && len(r.Namespaces) == 0 {
			return nearestANSI(r.Color)
		}
	}
	return ""
}

// setStatus applies a view status unless it is older than the one shown. A status read directly
// from core can reach the page after a newer status event, and must not overwrite it.
func (p *page) setStatus(st api.ViewStatus) bool {
	if p.status != nil && st.Seq <= p.status.Seq {
		return false
	}
	p.status = &st
	return true
}
