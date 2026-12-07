package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NovelAI/luns/core/api"
)

// detailExtras holds what a detail page shows besides the live object:
// data that core loads on demand for the overview sections, once per
// activation, the related lists, the line cursor, the search, the folds, and
// the revealed secret values.
type detailExtras struct {
	revealAll bool
	loaded    bool
	cursor    int
	search    string
	// linkIdx chooses among several links on the cursor line.
	linkIdx int
	// toggled holds the folds the user flipped from their default state.
	toggled map[string]bool
	// lines is the page as laid out by the last update; keys act on it and
	// the screen draws it. shown and top are the cursor and first line as
	// laid out: until the page has settled, cursor and the page's scroll
	// keep the position from before a reactivation, which may lie past the
	// lines loaded so far.
	lines []dline
	shown int
	top   int
	// ready is set once the on-demand data has loaded.
	ready bool
	// yaml caches the split YAML of yamlOf.
	yaml   []string
	yamlOf *api.Detail

	// chain is the owner chain from OwnerChain, for an owners section.
	chain     []api.OwnerRef
	chainErr  string
	chainDone bool
	// metrics is the usage for a usage section.
	metrics    *api.PodMetrics
	metricsErr string
	// env holds the resolved environment of each container of an env section.
	env    map[string]api.ContainerEnv
	envErr string
	// secret holds the values of a secret section once revealed.
	secret    *api.SecretData
	secretErr string
	usedBy    *api.UsedByResult
	usedByErr string
	revealed  map[string]string
	subs      []*subview
}

// subview is a live list inside a detail page, from a related section of
// the overview. It reads only the rows on screen.
type subview struct {
	key     string
	title   string
	spec    api.ViewSpec
	columns []string
	// rollback rows are ReplicaSets that ctrl-l rolls back to.
	rollback bool

	id    api.ViewID
	err   string
	cols  []api.Column
	state api.ViewState
	total int
	// off and rows hold the last window read; dirty means the view changed since.
	off   int
	rows  []api.Row
	dirty bool
}

// subviewLimit is the number of rows a subview shows; a line below opens
// the whole list as a table.
const subviewLimit = 100

func (x *detailExtras) sub(key string) *subview {
	for _, s := range x.subs {
		if s.key == key {
			return s
		}
	}
	return nil
}

// newExtras keeps the position, search, folds, and reveal mode of a page
// across a reactivation and drops the loaded data, which loads again.
func newExtras(prev *detailExtras) *detailExtras {
	x := &detailExtras{revealed: map[string]string{}, toggled: map[string]bool{}}
	if prev != nil {
		x.revealAll, x.cursor, x.search = prev.revealAll, prev.cursor, prev.search
		if prev.toggled != nil {
			x.toggled = prev.toggled
		}
	}
	return x
}

// newDetail builds a detail page. revealAll shows a Secret's values decoded, as k9s x does.
func newDetail(ref api.ObjectRef, revealAll bool) *page {
	return &page{kind: pageYAML, ref: ref, title: "Detail", extras: &detailExtras{revealAll: revealAll}}
}

// knownField is a column of the table row a detail page was opened from.
type knownField struct {
	name, text, color string
}

// rowDetail builds a detail page for a row of the current table page. Until
// the full object arrives, the page shows the row's cells.
func (m *model) rowDetail(row api.Row, revealAll bool) *page {
	d := newDetail(row.Ref, revealAll)
	p := m.page()
	if p == nil || p.kind != pageTable || p.status == nil {
		return d
	}
	d.knownKind = p.rkind.Kind
	for i, c := range p.status.Columns {
		if i >= len(row.Cells) || c.Name == "Name" {
			continue
		}
		text, color := cellText(row.Cells[i], m.now)
		if text != "" {
			d.known = append(d.known, knownField{name: c.Name, text: text, color: color})
		}
	}
	return d
}

// knownLines draws what a detail page knows while the full object loads:
// the name and namespace, and the cells of the row it was opened from.
func (m *model) knownLines(p *page) []string {
	kind := p.ref.GVR.Resource
	if p.knownKind != "" {
		kind = p.knownKind
	}
	out := []string{"", "  " + sgr(kind+" "+p.ref.Name, bold), ""}
	fields := []knownField{{name: "Name", text: p.ref.Name}}
	if p.ref.Namespace != "" {
		fields = append(fields, knownField{name: "Namespace", text: p.ref.Namespace})
	}
	fields = append(fields, p.known...)
	w := 0
	for _, f := range fields {
		w = max(w, width(f.name))
	}
	for _, f := range fields {
		v := f.text
		if f.color != "" {
			v = sgr(v, f.color)
		}
		out = append(out, "  "+fit(f.name, min(w, 30))+"  "+v)
	}
	return append(out, "", "  "+sgr("loading the full object…", gray))
}

type extrasMsg struct {
	p     *page
	x     *detailExtras
	apply func(x *detailExtras)
}

type revealMsg struct {
	p     *page
	key   string
	value string
	err   error
}

func (m *model) onExtras(msg extrasMsg) {
	if msg.p.extras == msg.x {
		msg.apply(msg.x)
	}
}

// detailExtrasCmd keeps the related lists of a detail page in step with its
// object and, once per activation, loads what its sections load on demand:
// the owner chain, used by, pod usage, the resolved environment, and a
// Secret's values when the page opened with every value revealed.
func (m *model) detailExtrasCmd(p *page) tea.Cmd {
	x := p.extras
	if x == nil || p.detail == nil || p.detailID == "" {
		return nil
	}
	m.syncSubviews(p)
	if x.loaded {
		return nil
	}
	x.loaded = true
	parent := m.ctx
	sections := p.detail.Overview
	revealAll := x.revealAll
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		var fns []func(*detailExtras)
		for _, s := range sections {
			switch {
			case s.Kind == api.SectionOwners && s.Owners != nil:
				chain, err := m.c.OwnerChain(ctx, s.Owners.Ref)
				fns = append(fns, func(x *detailExtras) {
					x.chain, x.chainDone = chain, true
					if err != nil {
						x.chainErr = oneLine(err.Error())
					}
				})
			case s.Kind == api.SectionUsedBy && s.UsedBy != nil:
				r, err := m.c.UsedBy(ctx, *s.UsedBy)
				fns = append(fns, func(x *detailExtras) {
					if err != nil {
						x.usedByErr = oneLine(err.Error())
					} else {
						x.usedBy = &r
					}
				})
			case s.Kind == api.SectionUsage && s.Usage != nil:
				met, err := m.c.PodMetrics(ctx, s.Usage.Ref)
				fns = append(fns, func(x *detailExtras) {
					if err != nil {
						x.metricsErr = oneLine(err.Error())
					} else {
						x.metrics = &met
					}
				})
			case s.Kind == api.SectionEnv && s.Env != nil:
				envs := map[string]api.ContainerEnv{}
				var envErr error
				for _, c := range s.Env.Containers {
					e, err := m.c.PodEnv(ctx, s.Env.Ref, c.Container)
					if err != nil {
						envErr = err
						break
					}
					envs[c.Container] = e
				}
				fns = append(fns, func(x *detailExtras) {
					x.env = envs
					if envErr != nil {
						x.envErr = oneLine(envErr.Error())
					}
				})
			case s.Kind == api.SectionSecret && s.Secret != nil && revealAll:
				sd, err := m.c.SecretData(ctx, s.Secret.Ref)
				fns = append(fns, func(x *detailExtras) { x.setSecret(sd, err, "") })
			}
		}
		return extrasMsg{p: p, x: x, apply: func(x *detailExtras) {
			for _, f := range fns {
				f(x)
			}
			x.ready = true
		}}
	}
}

// setSecret stores a Secret's values. With revealAll set it reveals every
// value; otherwise it reveals the one key given, if any.
func (x *detailExtras) setSecret(sd api.SecretData, err error, key string) {
	if err != nil {
		x.secretErr = oneLine(err.Error())
		return
	}
	x.secret, x.secretErr = &sd, ""
	for _, e := range sd.Entries {
		if x.revealAll || "secret/"+e.Key == key {
			x.revealed["secret/"+e.Key] = e.Value
		}
	}
}

// secretValue returns a loaded Secret value by its reveal key.
func (x *detailExtras) secretValue(key string) (api.SecretEntry, bool) {
	if x.secret == nil {
		return api.SecretEntry{}, false
	}
	for _, e := range x.secret.Entries {
		if "secret/"+e.Key == key {
			return e, true
		}
	}
	return api.SecretEntry{}, false
}

// syncSubviews opens the lists of the page's related sections. A list whose
// spec is unchanged stays open; one whose section went away or changed its
// spec is closed.
func (m *model) syncSubviews(p *page) {
	x, d := p.extras, p.detail
	var want []*subview
	for _, sec := range d.Overview {
		if sec.Kind == api.SectionRelated && sec.Related != nil {
			g := sec.Related.Spec.GVR
			want = append(want, &subview{key: "rel/" + sec.Title, title: sec.Title, spec: sec.Related.Spec, columns: sec.Related.Columns,
				rollback: g.Group == "apps" && g.Resource == "replicasets"})
		}
	}
	old := x.subs
	x.subs = nil
	for _, w := range want {
		var keep *subview
		for i, o := range old {
			if o != nil && o.key == w.key && reflect.DeepEqual(o.spec, w.spec) {
				keep, old[i] = o, nil
				break
			}
		}
		if keep == nil {
			keep = w
			if id, err := m.c.OpenView(w.spec); err != nil {
				w.err = oneLine(err.Error())
			} else {
				w.id = id
				m.statSubview(w)
			}
		}
		x.subs = append(x.subs, keep)
	}
	for _, o := range old {
		if o != nil && o.id != "" {
			m.c.CloseView(o.id)
		}
	}
}

// statSubview reads the state, columns, and row count of a subview. Its
// rows are read when they come on screen.
func (m *model) statSubview(s *subview) {
	if s.id == "" {
		return
	}
	if st, err := m.c.ViewStatus(s.id); err == nil {
		s.cols, s.state = st.Columns, st.State
	}
	if w, err := m.c.Window(s.id, 0, 0); err == nil {
		s.total = w.Total
	}
	s.dirty = true
}

// fillSubview reads rows [from, to) of a subview unless the last window
// already holds them.
func (m *model) fillSubview(s *subview, from, to int) {
	if s.id == "" || from >= to {
		return
	}
	if !s.dirty && from >= s.off && to <= s.off+len(s.rows) {
		return
	}
	w, err := m.c.Window(s.id, from, to-from)
	if err != nil {
		return
	}
	s.off, s.rows, s.total, s.dirty = w.Offset, w.Rows, w.Total, false
}

func (m *model) subviewChanged(p *page, id api.ViewID) {
	if p.extras == nil {
		return
	}
	for _, s := range p.extras.subs {
		if s.id == id {
			m.statSubview(s)
		}
	}
}

func (m *model) closeSubviews(p *page) {
	for _, s := range p.extras.subs {
		if s.id != "" {
			m.c.CloseView(s.id)
			s.id = ""
		}
	}
}

func (m *model) onReveal(msg revealMsg) {
	x := msg.p.extras
	if x == nil {
		return
	}
	if msg.err != nil {
		x.revealed[msg.key] = "\x00" + oneLine(msg.err.Error())
		return
	}
	x.revealed[msg.key] = msg.value
}

// ---- lines ----

// dline is one line of a detail page. Lines with an action can be selected
// with the cursor: Enter opens a link (left and right choose among several),
// toggles a fold, opens a whole list as a table, or runs an overview action;
// x reveals the secret value at reveal, or every value of the secret section
// at secret; ctrl-l rolls back to the ReplicaSet at rollback; c copies a text
// block or a secret value.
type dline struct {
	text     string
	links    []dlink
	reveal   string
	envRef   *api.EnvVar
	secret   *api.SecretSection
	rollback *api.ObjectRef
	revision string
	fold     string
	copy     *api.TextBlock
	view     *api.ViewSpec
	action   *api.OverviewAction
	// yaml marks a raw YAML line, coloured when drawn; raw marks other text
	// that is cleaned of control characters only when drawn.
	yaml bool
	raw  bool
	// sub and row mark a line of a subview: row -1 is its column header.
	// Its text is set once the row is read.
	sub *subview
	row int
}

// dlink is an object a line links to, with the name the view line shows.
type dlink struct {
	label string
	ref   api.ObjectRef
}

const masked = "••••••••"

// detailLines builds the structure of a detail page: the overview sections
// in core's order, then the YAML. Subview rows are placeholders until
// setSubviewTexts fills them.
func (m *model) detailLines(p *page) []dline {
	d := p.detail
	x := p.extras
	if d == nil || x == nil {
		return nil
	}
	out := m.overviewLines(p, x)
	out = append(out, dline{text: sgr("YAML", bold, blue)})
	if x.yamlOf != d {
		x.yaml, x.yamlOf = strings.Split(strings.TrimRight(d.YAML, "\n"), "\n"), d
	}
	for _, l := range x.yaml {
		out = append(out, dline{text: l, yaml: true})
	}
	return out
}

// revealedText is a secret value as shown: masked until revealed, an error
// in red when reading it failed.
func revealedText(x *detailExtras, key string) string {
	v, ok := x.revealed[key]
	switch {
	case !ok:
		return masked + sgr("  x reveals", gray)
	case strings.HasPrefix(v, "\x00"):
		return sgr(v[1:], red)
	}
	lines := strings.Split(v, "\n")
	s := clean(lines[0])
	if len(lines) > 1 {
		s += sgr(fmt.Sprintf("  (+%d lines)", len(lines)-1), gray)
	}
	return s
}

// subviewLines lays out a subview: its title, its state while it loads,
// then a placeholder per row up to subviewLimit.
func (m *model) subviewLines(s *subview, x *detailExtras) []dline {
	key := "sec/" + s.title
	folded := x.folded(key, false)
	synced := s.state == api.ViewSynced || s.state == api.ViewStale
	out := []dline{sectionHeader(s.title, key, folded, s.total)}
	if folded {
		return append(out, dline{})
	}
	switch {
	case s.err != "":
		out = append(out, dline{text: "  " + sgr(s.err, red)})
	case !synced:
		out = append(out, dline{text: "  " + sgr("loading… ("+string(s.state)+")", gray)})
	case s.total == 0:
		out = append(out, dline{text: "  " + sgr("none", gray)})
	default:
		out = append(out, dline{sub: s, row: -1})
		n := min(s.total, subviewLimit)
		for i := range n {
			out = append(out, dline{sub: s, row: i})
		}
		if s.total > n {
			spec := s.spec
			out = append(out, dline{text: "  " + sgr(fmt.Sprintf("… %d more, enter opens the list", s.total-n), gray), view: &spec})
		}
	}
	return append(out, dline{})
}

// setSubviewTexts fills the subview lines whose rows were read, aligning
// the columns over those rows.
func (m *model) setSubviewTexts(lines []dline) {
	byView := map[*subview][]int{}
	for i, l := range lines {
		if l.sub != nil {
			byView[l.sub] = append(byView[l.sub], i)
		}
	}
	for s, idx := range byView {
		want := s.columns
		if len(want) == 0 {
			for _, c := range s.cols {
				want = append(want, c.Name)
			}
		}
		colIdx := make([]int, 0, len(want))
		head := make([]string, 0, len(want))
		for _, name := range want {
			for i, c := range s.cols {
				if c.Name == name {
					colIdx = append(colIdx, i)
					head = append(head, strings.ToUpper(name))
				}
			}
		}
		rows := make([][]cellOut, len(s.rows))
		for r, row := range s.rows {
			rows[r] = make([]cellOut, len(colIdx))
			for j, ci := range colIdx {
				if ci < len(row.Cells) {
					text, color := cellText(row.Cells[ci], m.now)
					rows[r][j] = cellOut{text: text}
					if color != "" {
						rows[r][j].codes = []string{color}
					}
				}
			}
		}
		texts := tableLines(head, rows)
		for _, i := range idx {
			l := &lines[i]
			if l.row < 0 {
				l.text = texts[0]
				continue
			}
			r := l.row - s.off
			if r < 0 || r >= len(s.rows) {
				continue
			}
			l.text = texts[r+1]
			ref := s.rows[r].Ref
			l.links = []dlink{{m.linkLabel(ref), ref}}
			if s.rollback {
				l.rollback = &ref
				for j, h := range head {
					if h == "REVISION" {
						l.revision = rows[r][j].text
					}
				}
			}
		}
	}
}

// columns aligns rows of plain text cells into lines.
func columns(rows [][]string) []string {
	if len(rows) == 0 {
		return nil
	}
	widths := make([]int, len(rows[0]))
	for _, r := range rows {
		for j, c := range r {
			if j < len(widths) {
				widths[j] = max(widths[j], min(width(c), 80))
			}
		}
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		var b strings.Builder
		for j, c := range r {
			if j > 0 {
				b.WriteString("  ")
			}
			if j == len(r)-1 {
				b.WriteString(c)
			} else {
				b.WriteString(fit(c, widths[j]))
			}
		}
		out[i] = b.String()
	}
	return out
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func humanBytes(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1fGi", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%dMi", b>>20)
	case b >= 1<<10:
		return fmt.Sprintf("%dKi", b>>10)
	}
	return fmt.Sprintf("%d", b)
}

// ---- layout ----

// detailHeight is the number of lines the body of a detail page shows.
func (m *model) detailHeight() int { return max(m.h-3, 1) }

// layoutDetail lays out a detail page after an update: it keeps the cursor
// on screen and reads the subview rows that are visible, and only those.
func (m *model) layoutDetail(p *page) {
	x := p.extras
	if p.detail == nil || x == nil {
		return
	}
	h := m.detailHeight()
	lines := m.detailLines(p)
	cur := max(0, min(x.cursor, len(lines)-1))
	top := p.scroll
	if cur < top {
		top = cur
	}
	if cur >= top+h {
		top = cur - h + 1
	}
	top = max(0, min(top, max(len(lines)-h, 0)))
	x.shown, x.top = cur, top
	if x.settled() {
		x.cursor, p.scroll = cur, top
	}
	type span struct{ from, to int }
	visible := map[*subview]span{}
	for i := top; i < len(lines) && i < top+h; i++ {
		l := lines[i]
		if l.sub == nil || l.row < 0 {
			continue
		}
		sp, ok := visible[l.sub]
		if !ok {
			sp = span{l.row, l.row + 1}
		}
		visible[l.sub] = span{min(sp.from, l.row), max(sp.to, l.row+1)}
	}
	for s, sp := range visible {
		m.fillSubview(s, sp.from, sp.to)
	}
	m.setSubviewTexts(lines)
	x.lines = lines
}

// settled reports whether the page has loaded everything it shows, so that
// its line count no longer grows by itself.
func (x *detailExtras) settled() bool {
	if !x.ready {
		return false
	}
	for _, s := range x.subs {
		if s.err == "" && s.state != api.ViewSynced && s.state != api.ViewStale {
			return false
		}
	}
	return true
}

// searchLines is the whole page with every subview row read, for search.
func (m *model) searchLines(p *page) []dline {
	lines := m.detailLines(p)
	for _, s := range p.extras.subs {
		m.fillSubview(s, 0, min(s.total, subviewLimit))
	}
	m.setSubviewTexts(lines)
	return lines
}

// ---- keys and rendering ----

func (m *model) detailMove(p *page, d int) {
	x := p.extras
	c := max(0, min(x.shown+d, len(x.lines)-1))
	if c != x.shown {
		x.linkIdx = 0
	}
	x.cursor = c
}

// searchMatches returns the indices of lines that contain the search, ignoring case.
func searchMatches(lines []dline, q string) []int {
	if q == "" {
		return nil
	}
	q = strings.ToLower(q)
	var out []int
	for i, l := range lines {
		if strings.Contains(strings.ToLower(ansiStrip(l.text)), q) {
			out = append(out, i)
		}
	}
	return out
}

// cursorLine is the line under the cursor as last laid out.
func (x *detailExtras) cursorLine() dline {
	if x.shown >= 0 && x.shown < len(x.lines) {
		return x.lines[x.shown]
	}
	return dline{}
}

// link is the link Enter opens on a line.
func (x *detailExtras) link(l dline) *dlink {
	if len(l.links) == 0 {
		return nil
	}
	return &l.links[min(x.linkIdx, len(l.links)-1)]
}

func (m *model) detailKey(p *page, key string) (tea.Cmd, bool) {
	x := p.extras
	if x == nil {
		return nil, false
	}
	cur := x.cursorLine()
	jump := func(matches []int, from int) {
		i := sort.SearchInts(matches, from)
		if i < len(matches) {
			x.cursor = matches[i]
		} else if len(matches) > 0 {
			x.cursor = matches[0]
		}
		x.linkIdx = 0
	}
	switch key {
	case "e":
		return m.startEdit(p.ref), true
	case "/":
		m.input("search:", x.search, func(m *model, text string) tea.Cmd {
			x.search = text
			matches := searchMatches(m.searchLines(p), text)
			if text != "" && len(matches) == 0 {
				m.setMsg("no match for "+text, true)
				return nil
			}
			jump(matches, x.shown)
			return nil
		})
		return nil, true
	case "n", "N":
		matches := searchMatches(m.searchLines(p), x.search)
		if len(matches) == 0 {
			return nil, true
		}
		if key == "n" {
			jump(matches, x.shown+1)
		} else {
			i := sort.SearchInts(matches, x.shown) - 1
			x.cursor = matches[(i+len(matches))%len(matches)]
			x.linkIdx = 0
		}
		return nil, true
	case "ctrl+s":
		return m.saveYAML(p), true
	case "enter":
		switch {
		case x.link(cur) != nil:
			return m.push(newDetail(x.link(cur).ref, false)), true
		case cur.fold != "":
			x.toggled[cur.fold] = !x.toggled[cur.fold]
		case cur.action != nil:
			return m.overviewAction(p.ref, *cur.action), true
		case cur.view != nil:
			s := *cur.view
			t := m.newTable(s.Context, s.GVR, s.Namespaces)
			t.spec.LabelSelector, t.baseSel = s.LabelSelector, s.LabelSelector
			t.spec.FieldSelector, t.spec.OwnerUID = s.FieldSelector, s.OwnerUID
			t.crumb = strings.ToLower(p.detail.Kind) + "/" + p.ref.Name
			return m.push(t), true
		}
		return nil, true
	case "left", "right":
		if n := len(cur.links); n > 1 {
			d := 1
			if key == "left" {
				d = n - 1
			}
			x.linkIdx = (min(x.linkIdx, n-1) + d) % n
		}
		return nil, true
	case "c":
		if b := cur.copy; b != nil {
			if b.Binary {
				m.setMsg(b.Name+" is binary; it is not copied", true)
				return nil, true
			}
			m.setMsg("copied "+b.Name+" to the clipboard", false)
			return tea.SetClipboard(b.Text), true
		}
		if cur.secret != nil && cur.reveal != "" {
			return m.withSecret(p, cur.secret, cur.reveal, true), true
		}
		return nil, true
	case "x":
		switch {
		case cur.secret != nil && cur.reveal == "":
			// x on the section title reveals or hides every value.
			x.revealAll = !x.revealAll
			for k := range x.revealed {
				if strings.HasPrefix(k, "secret/") {
					delete(x.revealed, k)
				}
			}
			if x.revealAll {
				return m.withSecret(p, cur.secret, "", false), true
			}
			return nil, true
		case cur.reveal == "":
			return nil, true
		}
		if _, ok := x.revealed[cur.reveal]; ok {
			delete(x.revealed, cur.reveal)
			return nil, true
		}
		if cur.secret != nil {
			return m.withSecret(p, cur.secret, cur.reveal, false), true
		}
		if v := cur.envRef; v != nil {
			ref := api.ObjectRef{Context: p.ref.Context, GVR: api.GVR{Version: "v1", Resource: "secrets"}, Namespace: p.ref.Namespace, Name: v.RefName}
			if v.Link != nil {
				ref = *v.Link
			}
			key, parent := cur.reveal, m.ctx
			return func() tea.Msg {
				ctx, cancel := context.WithTimeout(parent, 30*time.Second)
				defer cancel()
				val, err := m.c.SecretValue(ctx, ref, v.RefKey)
				return revealMsg{p: p, key: key, value: val, err: err}
			}, true
		}
		return nil, true
	case "ctrl+l":
		if cur.rollback != nil {
			m.rollbackDialog(*cur.rollback, cur.revision)
		}
		return nil, true
	case "J":
		if p.detail == nil {
			return nil, true
		}
		o := controllerOf(p.detail.Owners)
		if o == nil {
			m.setMsg(nsName(p.ref)+" has no owner", true)
			return nil, true
		}
		return m.onOwner(ownerMsg{t: m.tab(), owner: o, of: p.ref}), true
	case "l":
		if hasWorkloadLog(p.ref.GVR) {
			return m.openWorkloadLogs(p.ref), true
		}
	}
	// An overview action runs with its key from anywhere on the page.
	if p.detail != nil {
		for _, sec := range p.detail.Overview {
			for i := range sec.Actions {
				if a := &sec.Actions[i]; a.Key != "" && a.Key == key {
					return m.overviewAction(p.ref, *a), true
				}
			}
		}
	}
	return nil, false
}

// withSecret reveals or copies a value of a secret section, reading the
// Secret's values through SecretData first if they are not loaded yet. An
// empty key with copy unset reveals every value, for revealAll.
func (m *model) withSecret(p *page, sec *api.SecretSection, key string, copyIt bool) tea.Cmd {
	x := p.extras
	reveal := key
	if copyIt {
		reveal = ""
	}
	// copied reports a copy on the status line and returns the value to copy.
	copied := func(sd *api.SecretData) (string, bool) {
		for _, e := range sd.Entries {
			if "secret/"+e.Key != key {
				continue
			}
			if e.Binary {
				m.setMsg(e.Key+" is binary; it is not copied", true)
				return "", false
			}
			m.setMsg("copied "+e.Key+" to the clipboard", false)
			return e.Value, true
		}
		return "", false
	}
	if x.secret != nil {
		x.setSecret(*x.secret, nil, reveal)
		if !copyIt {
			return nil
		}
		if v, ok := copied(x.secret); ok {
			return tea.SetClipboard(v)
		}
		return nil
	}
	parent, ref := m.ctx, sec.Ref
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		sd, err := m.c.SecretData(ctx, ref)
		apply := func(x *detailExtras) {
			x.setSecret(sd, err, reveal)
			if err == nil && copyIt {
				copied(&sd)
			}
		}
		cmds := tea.BatchMsg{func() tea.Msg { return extrasMsg{p: p, x: x, apply: apply} }}
		if err == nil && copyIt {
			for _, e := range sd.Entries {
				if "secret/"+e.Key == key && !e.Binary {
					cmds = append(cmds, tea.SetClipboard(e.Value))
				}
			}
		}
		return cmds
	}
}

// overviewAction runs an action of an overview section through core, after
// a yes or no question when the action asks for one. A protected namespace
// asks for its confirmation text as other actions do.
func (m *model) overviewAction(ref api.ObjectRef, a api.OverviewAction) tea.Cmd {
	run := func(m *model) tea.Cmd {
		return m.act(strings.ToLower(a.Label)+" "+nsName(ref), "", func(ctx context.Context, confirm string) (any, error) {
			return m.c.RunOverviewAction(ctx, ref, a.ID, confirm)
		}, func(m *model, res any) tea.Cmd {
			m.setMsg(res.(api.ActionResult).Message, false)
			return nil
		})
	}
	if a.Confirm {
		m.ask(fmt.Sprintf("%s %s in %s?", a.Label, nsName(ref), ref.Context), run)
		return nil
	}
	return run(m)
}

// detailHint describes what the keys do on the cursor line, for the view line.
func (m *model) detailHint(p *page) string {
	x := p.extras
	if x == nil {
		return ""
	}
	cur := x.cursorLine()
	var parts []string
	if l := x.link(cur); l != nil {
		s := "enter opens " + l.label
		if n := len(cur.links); n > 1 {
			s += fmt.Sprintf(" (%d/%d, left/right choose)", min(x.linkIdx, n-1)+1, n)
		}
		parts = append(parts, s)
	} else if cur.action != nil {
		parts = append(parts, "enter runs "+cur.action.Label)
	} else if cur.fold != "" {
		parts = append(parts, "enter folds or expands")
	}
	if cur.secret != nil {
		if cur.reveal == "" {
			parts = append(parts, "x reveals or hides all")
		} else {
			parts = append(parts, "x reveals, c copies")
		}
	}
	if cur.copy != nil {
		parts = append(parts, "c copies "+cur.copy.Name)
	}
	return strings.Join(parts, ", ")
}

// saveYAML writes the object's YAML to a file in the current directory.
func (m *model) saveYAML(p *page) tea.Cmd {
	if p.detail == nil {
		return nil
	}
	parts := []string{strings.ToLower(p.detail.Kind)}
	if p.ref.Namespace != "" {
		parts = append(parts, p.ref.Namespace)
	}
	parts = append(parts, p.ref.Name)
	dir, _ := os.Getwd()
	path := filepath.Join(dir, strings.Join(parts, "-")+".yaml")
	if err := writeAtomic(path, []byte(p.detail.YAML)); err != nil {
		m.errMsg(fmt.Errorf("saving YAML: %w", err))
		return nil
	}
	m.setMsg("saved YAML to "+path, false)
	return nil
}

// renderDetail draws the visible lines of the page laid out by the last update.
func (m *model) renderDetail(p *page, h int) []string {
	if p.detail == nil {
		if p.derr != nil {
			return failedPanel("Could not load "+p.ref.Name, p.derr, nil, m.now)
		}
		return m.knownLines(p)
	}
	x := p.extras
	if x.lines == nil {
		m.layoutDetail(p)
	}
	lines := x.lines
	q := strings.ToLower(x.search)
	var out []string
	for i := x.top; i < len(lines) && i < x.top+h; i++ {
		l := lines[i].text
		switch {
		case lines[i].yaml:
			l = yamlLine(clean(l))
		case lines[i].raw:
			l = clean(l)
		}
		switch {
		case i == x.shown:
			l = sgr(fit(ansiStrip(l), m.w), reverse)
		case q != "" && strings.Contains(strings.ToLower(ansiStrip(l)), q):
			l = sgr(fit(ansiStrip(l), m.w), yellow, reverse)
		}
		out = append(out, l)
	}
	return out
}
