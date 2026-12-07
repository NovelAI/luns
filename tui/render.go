package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NovelAI/luns/core/api"
)

func (m *model) View() tea.View {
	defer m.catch()
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "luns"
	return v
}

func (m *model) render() string {
	if m.w <= 0 || m.h <= 0 {
		return ""
	}
	if m.quitting {
		return ""
	}
	lines := make([]string, 0, m.h)
	lines = append(lines, m.renderTabBar(), m.renderViewLine())
	bodyH := max(m.h-3, 0)
	var body []string
	if m.ov != nil {
		body = m.renderOverlay(bodyH)
	} else if p := m.page(); p != nil {
		switch p.kind {
		case pageTable:
			body = m.renderTablePage(p, bodyH)
		case pageYAML:
			body = m.renderDetail(p, bodyH)
		case pageContainers:
			body = m.renderContainers(p, bodyH)
		case pageLogs:
			body = m.renderLogs(p, bodyH)
		}
	}
	for len(body) < bodyH {
		body = append(body, "")
	}
	lines = append(lines, body[:bodyH]...)
	lines = append(lines, m.renderStatusLine())
	for i, l := range lines {
		lines[i] = fit(l, m.w)
	}
	return strings.Join(lines[:min(len(lines), m.h)], "\n")
}

func (m *model) renderTabBar() string {
	if len(m.tabs) == 0 {
		return sgr(" luns ", bold, reverse)
	}
	var b strings.Builder
	for i, t := range m.tabs {
		ci := m.contextInfo(t.context)
		label := fmt.Sprintf(" %d %s:%s ", i+1, m.shortName(t.context), t.root().title)
		if i == m.active {
			b.WriteString(sgr(label, bold, reverse))
		} else if c := m.contextHighlight(t.context); c != "" {
			b.WriteString(sgr(label, c))
		} else {
			b.WriteString(label)
		}
		b.WriteString(clusterMarker(ci.State))
		b.WriteString(" ")
	}
	return b.String()
}

func viewStateColor(s api.ViewState) string {
	switch s {
	case api.ViewSynced:
		return green
	case api.ViewFailed:
		return red
	}
	return yellow
}

func (m *model) renderViewLine() string {
	if m.ov != nil {
		switch m.ov.kind {
		case ovContexts:
			return sgr("Contexts", bold) + "  Enter opens a tab, esc closes"
		case ovPortForwards:
			return sgr("Port-forwards", bold) + "  ctrl-d stops the selected forward, esc closes"
		case ovHelp:
			return sgr("Help", bold) + "  esc closes"
		case ovDrain:
			return sgr("Drain", bold) + "  esc hides; the drain continues"
		case ovPicker:
			return sgr(m.ov.title, bold) + "  Enter selects, esc cancels"
		case ovLogSources:
			return sgr(m.ov.title, bold) + "  space toggles, a checks all, enter applies, esc cancels"
		case ovForm:
			return sgr("Confirm", bold)
		}
	}
	p := m.page()
	if p == nil {
		return ""
	}
	switch p.kind {
	case pageContainers:
		return sgr("Containers", bold) + "  " + refString(p.ref) + "  " + sgr("enter/l logs, p previous, s shell, a attach, shift-f port-forward", gray)
	case pageYAML:
		s := sgr("Detail", bold) + "  " + refString(p.ref)
		switch {
		case p.detail != nil && p.detail.Deleted:
			s += "  " + sgr("[deleted]", red, bold)
		case p.detail != nil:
			s += "  " + sgr("live", green)
		}
		if h := m.detailHint(p); h != "" {
			s += "  " + sgr(h, gray)
		}
		return s
	case pageLogs:
		return m.logViewLine(p)
	}
	parts := []string{}
	title := sgr(p.title, bold)
	if p.crumb != "" {
		title = p.crumb + " › " + title
	}
	parts = append(parts, title)
	if p.rkind.GVR.Resource == "" || p.rkind.Namespaced {
		ns := "all"
		if len(p.spec.Namespaces) > 0 {
			ns = strings.Join(p.spec.Namespaces, ",")
		}
		parts = append(parts, "ns: "+ns)
		if favs := m.favs[p.spec.Context]; len(favs) > 0 {
			f := []string{"0:all"}
			for i, n := range favs {
				f = append(f, fmt.Sprintf("%d:%s", i+1, n))
			}
			parts = append(parts, sgr(strings.Join(f, " "), gray))
		}
	}
	if p.spec.LabelSelector != "" {
		parts = append(parts, "labels: "+p.spec.LabelSelector)
	}
	if p.spec.FieldSelector != "" {
		parts = append(parts, "fields: "+p.spec.FieldSelector)
	}
	if p.spec.OwnerUID != "" && p.crumb == "" {
		parts = append(parts, "owner: "+p.spec.OwnerUID)
	}
	if p.filter != "" {
		parts = append(parts, "filter: /"+p.filter)
	}
	if p.spec.Faults {
		parts = append(parts, sgr("faults", red))
	}
	if len(p.marks) > 0 {
		parts = append(parts, sgr(fmt.Sprintf("%d marked", len(p.marks)), magenta))
	}
	if st := p.status; st != nil {
		if m.showsRows(p) {
			parts = append(parts, num(p.win.Total)+" rows")
		}
		state := string(st.State)
		switch st.State {
		case api.ViewLoading:
			state += " " + progressText(st.Progress)
		case api.ViewStale:
			if st.StaleSince != nil {
				state += ", data " + humanDuration(m.now.Sub(*st.StaleSince)) + " old"
			}
		}
		parts = append(parts, sgr(state, viewStateColor(st.State)))
	}
	return strings.Join(parts, "  ")
}

func progressText(p api.Progress) string {
	if p.Total > 0 {
		return fmt.Sprintf("%s / ~%s", num(p.Loaded), num(p.Total))
	}
	return num(p.Loaded)
}

func refString(r api.ObjectRef) string {
	s := r.GVR.Resource + " "
	if r.Namespace != "" {
		s += r.Namespace + "/"
	}
	return s + r.Name + " (" + r.Context + ")"
}

func (m *model) renderStatusLine() string {
	if p := m.prompt; p != nil {
		s := p.label
		if p.kind != promptConfirm {
			if p.kind != promptCommand && p.kind != promptFilter {
				s += " "
			}
			s += p.text + sgr(" ", reverse)
		}
		if p.kind == promptCommand {
			if hint := m.completionHint(p.text); hint != "" {
				s += "  " + sgr(hint, gray)
			}
		}
		return s
	}
	if m.msg != "" && m.now.Sub(m.msgAt) < 10*time.Second {
		if m.msgErr {
			return sgr(m.msg, red)
		}
		return m.msg
	}
	hint := ":command  /filter  ?help"
	if t := m.tab(); t != nil {
		hint = t.context + "  " + hint
	}
	return sgr(hint, gray)
}

// showsRows reports whether a table page shows its rows rather than a state panel.
func (m *model) showsRows(p *page) bool {
	st := p.status
	if st == nil || p.openErr != "" {
		return false
	}
	switch st.State {
	case api.ViewSynced, api.ViewStale:
		return true
	case api.ViewFailed:
		return p.win.Total > 0
	}
	return false
}

// banner is the one-line notice above a table that shows stale or failed data.
func (m *model) banner(p *page) string {
	st := p.status
	if st == nil || !m.showsRows(p) {
		return ""
	}
	switch st.State {
	case api.ViewStale:
		age := "?"
		if st.StaleSince != nil {
			age = humanDuration(m.now.Sub(*st.StaleSince))
		}
		return sgr("Reconnecting: data is "+age+" old", yellow, reverse)
	case api.ViewFailed:
		msg := "failed"
		if st.Error != nil {
			msg = oneLine(st.Error.Message)
		}
		return sgr(msg+" (showing last known data)", red, reverse)
	}
	return ""
}

func (m *model) renderTablePage(p *page, h int) []string {
	t := m.tab()
	label := strings.ToLower(p.title)
	if p.openErr != "" {
		return failedPanel("Could not open "+label, &api.Error{Message: p.openErr}, nil, m.now)
	}
	st := p.status
	if st == nil {
		return []string{"", "  Opening " + label + "…"}
	}
	ci := m.contextInfo(t.context)
	switch st.State {
	case api.ViewConnecting:
		switch ci.State {
		case api.ClusterFailed:
			return failedPanel("Cannot connect to "+t.context, ci.Error, &ci, m.now)
		case api.ClusterAuthWaiting:
			return authPanel(ci)
		}
		return []string{"", fmt.Sprintf("  Connecting to %s… (%s)", t.context, ci.State)}
	case api.ViewAuthWaiting:
		return authPanel(ci)
	case api.ViewLoading:
		return progressPanel(label, st.Progress, m.w)
	case api.ViewFailed:
		if p.win.Total == 0 {
			if ci.State == api.ClusterFailed {
				return failedPanel("Cannot connect to "+t.context, ci.Error, &ci, m.now)
			}
			return failedPanel("Listing "+label+" failed", st.Error, nil, m.now)
		}
	}
	var out []string
	if b := m.banner(p); b != "" {
		out = append(out, b)
	}
	if p.win.Total == 0 {
		s := "  No " + label + " found"
		if len(p.spec.Namespaces) > 0 || p.spec.Search.Query != "" || p.spec.LabelSelector != "" || p.spec.FieldSelector != "" || p.spec.Faults || p.spec.OwnerUID != "" {
			s += " matching the filters"
		}
		return append(out, "", s+".")
	}
	return append(out, m.renderTable(p, st.Columns)...)
}

func progressPanel(label string, pr api.Progress, w int) []string {
	text := "  Listing " + label + ": " + progressText(pr)
	barW := min(max(w-4, 10), 60)
	var bar string
	if pr.Total > 0 {
		n := min(barW, pr.Loaded*barW/max(pr.Total, 1))
		bar = sgr(strings.Repeat("█", n), green) + sgr(strings.Repeat("░", barW-n), gray)
	} else {
		pos := (int(time.Now().UnixMilli()/100) % barW)
		bar = strings.Repeat("░", pos) + sgr("███", yellow)
	}
	return []string{"", text, "  " + bar}
}

func authPanel(ci api.ContextInfo) []string {
	msg := ci.AuthMessage
	if msg == "" {
		msg = "Waiting for the exec credential plugin"
	}
	return []string{"", sgr("  Authenticating to "+ci.Name, bold, yellow), "  " + msg, "", sgr("  esc cancels the login", gray)}
}

func failedPanel(title string, e *api.Error, ci *api.ContextInfo, now time.Time) []string {
	out := []string{"", sgr("  "+title, bold, red)}
	if e != nil {
		kind := string(e.Kind)
		if kind == "" {
			kind = "Error"
		}
		out = append(out, "  "+sgr(kind, red))
		for _, l := range strings.Split(strings.TrimRight(e.Message, "\n"), "\n") {
			out = append(out, "  "+clean(l))
		}
		if e.Detail != "" {
			out = append(out, "", "  Details (exec plugin output):")
			for _, l := range strings.Split(strings.TrimRight(e.Detail, "\n"), "\n") {
				out = append(out, "    "+clean(l))
			}
		}
	}
	if ci != nil {
		out = append(out, "")
		if ci.RetryAt != nil {
			if left := ci.RetryAt.Sub(now); left > 0 {
				out = append(out, fmt.Sprintf("  Next automatic retry in %s (at %s)", humanDuration(left), ci.RetryAt.Local().Format("15:04:05")))
			} else {
				out = append(out, "  Retrying now")
			}
		}
		out = append(out, sgr("  ctrl-r retries now", gray))
	}
	return out
}

// shownIndices are the columns a table shows: all, or all but the Wide
// ones after w hides them.
func (m *model) shownIndices(cols []api.Column) []int {
	var idx []int
	for i, c := range cols {
		if !c.Wide || !m.hideWide {
			idx = append(idx, i)
		}
	}
	return idx
}

// shownColumns names the columns of a table that the column cursor moves over.
func (m *model) shownColumns(p *page) []string {
	if p.status == nil {
		return nil
	}
	var out []string
	for _, i := range m.shownIndices(p.status.Columns) {
		out = append(out, p.status.Columns[i].Name)
	}
	return out
}

func (m *model) renderTable(p *page, cols []api.Column) []string {
	idx := m.shownIndices(cols)
	type cellOut struct{ text, color string }
	rows := make([][]cellOut, len(p.win.Rows))
	widths := make([]int, len(idx))
	for j, ci := range idx {
		widths[j] = width(headerText(p, cols[ci].Name))
	}
	for r, row := range p.win.Rows {
		rows[r] = make([]cellOut, len(idx))
		hl := ""
		if row.Highlight != nil {
			hl = nearestANSI(row.Highlight.Color)
		}
		for j, ci := range idx {
			var c api.Cell
			if ci < len(row.Cells) {
				c = row.Cells[ci]
			}
			text, color := cellText(c, m.now)
			if hl != "" && (cols[ci].Name == "Name" || cols[ci].Name == "Namespace") {
				color = hl
			}
			rows[r][j] = cellOut{text, color}
			widths[j] = max(widths[j], min(width(text), 60))
		}
	}
	// Drop columns from the right until the table fits, keeping Name.
	n := len(idx)
	total := func(n int) int {
		s := 0
		for j := 0; j < n; j++ {
			s += widths[j]
		}
		return s + 2*(n-1)
	}
	for n > 1 && total(n) > m.w {
		n--
	}
	if n == 1 {
		widths[0] = min(widths[0], m.w)
	}
	line := func(cells []cellOut, header, selected, marked bool) string {
		var b strings.Builder
		for j := 0; j < n; j++ {
			if j > 0 {
				b.WriteString("  ")
			}
			text := fit(cells[j].text, widths[j])
			if j == n-1 {
				text = strings.TrimRight(text, " ")
			}
			switch {
			case header && j == p.colCur:
				text = sgr(text, "4")
			case marked && !selected:
				text = sgr(text, magenta, bold)
			case !selected && !header && cells[j].color != "":
				text = sgr(text, cells[j].color)
			}
			b.WriteString(text)
		}
		s := b.String()
		switch {
		case header:
			return sgr(fit(s, m.w), bold)
		case selected:
			return sgr(fit(s, m.w), reverse)
		}
		return s
	}
	head := make([]cellOut, len(idx))
	for j, ci := range idx {
		head[j] = cellOut{text: headerText(p, cols[ci].Name)}
	}
	out := []string{line(head, true, false, false)}
	for r := range rows {
		_, marked := p.marks[p.win.Rows[r].Key]
		out = append(out, line(rows[r], false, p.win.Offset+r == p.sel, marked))
	}
	return out
}

// yamlLine colours the key of a YAML line.
func yamlLine(l string) string {
	k, v, ok := strings.Cut(l, ":")
	if !ok {
		return l
	}
	name := strings.TrimPrefix(strings.TrimLeft(k, " "), "- ")
	if name == "" || strings.ContainsAny(name, " \"'") {
		return l
	}
	return sgr(k, cyan) + ":" + v
}

// headerText is a column header with the sort marker of the sort in effect:
// an up arrow for ascending order, a down arrow for descending. Age columns
// sort newest first in ascending order.
func headerText(p *page, name string) string {
	h := strings.ToUpper(name)
	if p.status != nil && p.status.Sort.Column == name {
		if p.status.Sort.Desc {
			return h + "↓"
		}
		return h + "↑"
	}
	return h
}
