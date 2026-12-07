package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/NovelAI/luns/core/api"
)

func (m *model) openContexts(newTab bool) {
	m.ov = &overlay{kind: ovContexts, newTab: newTab}
	if t := m.tab(); t != nil {
		for i, c := range m.contexts {
			if c.Name == t.context {
				m.ov.sel = i
			}
		}
	}
}

func (m *model) overlayLen() int {
	switch m.ov.kind {
	case ovContexts:
		return len(m.contexts)
	case ovPortForwards:
		return len(m.pfs)
	case ovPicker:
		return len(m.ov.items)
	case ovLogSources:
		return m.ov.src.len()
	case ovDrain:
		if m.drain != nil {
			return len(m.drain.Pods)
		}
	}
	return 0
}

// overlayKey handles a key in an overlay. ok is false for keys the overlay
// leaves to the global handler.
func (m *model) overlayKey(key string) (tea.Cmd, bool) {
	ov := m.ov
	n := m.overlayLen()
	if ov.kind == ovLogSources {
		if cmd, ok := m.sourcePickerKey(key); ok {
			return cmd, true
		}
	}
	switch key {
	case "j", "down":
		ov.sel = min(ov.sel+1, max(n-1, 0))
		return nil, true
	case "k", "up":
		ov.sel = max(ov.sel-1, 0)
		return nil, true
	case "g", "home":
		ov.sel = 0
		return nil, true
	case "G", "end":
		ov.sel = max(n-1, 0)
		return nil, true
	case "esc", "q":
		if ov.kind == ovContexts && len(m.tabs) == 0 {
			if key == "q" {
				return m.quit(), true
			}
			return nil, true
		}
		m.closeOverlay()
		return nil, true
	case "enter":
		switch ov.kind {
		case ovContexts:
			if ov.sel < len(m.contexts) {
				return m.focusOrOpen(m.contexts[ov.sel].Name, ov.newTab), true
			}
		case ovPicker:
			m.ov = nil
			if ov.sel < len(ov.items) {
				return ov.onPick(m, ov.sel), true
			}
		}
		return nil, true
	case "ctrl+d":
		if ov.kind == ovPortForwards && ov.sel < len(m.pfs) {
			pf := m.pfs[ov.sel]
			m.c.StopPortForward(pf.ID)
			m.removePF(pf.ID)
			m.setMsg("stopped port-forward to "+nsName(pf.Spec.Target), false)
			ov.sel = max(min(ov.sel, len(m.pfs)-1), 0)
			return nil, true
		}
	case "ctrl+r":
		if ov.kind == ovContexts && ov.sel < len(m.contexts) {
			m.c.RetryNow(m.contexts[ov.sel].Name)
			return nil, true
		}
	}
	// Tab keys, the command line, and quitting stay available.
	switch key {
	case ":", "ctrl+c":
		return nil, false
	case "?", "ctrl+t", "ctrl+w", "[", "]":
		if len(m.tabs) == 0 && key != "?" && key != "ctrl+t" {
			return nil, true
		}
		m.ov = nil
		return nil, false
	}
	return nil, true
}

// closeOverlay returns to the active tab, or to the context list when no tab is open.
func (m *model) closeOverlay() {
	m.ov = nil
	if len(m.tabs) == 0 {
		m.openContexts(false)
		return
	}
	m.refresh()
}

func (m *model) renderOverlay(h int) []string {
	ov := m.ov
	switch ov.kind {
	case ovContexts:
		return m.renderContexts(h)
	case ovPortForwards:
		return m.renderPortForwards(h)
	case ovHelp:
		return m.renderHelp(h)
	case ovDrain:
		return m.renderDrain(h)
	case ovForm:
		return m.renderForm(ov.form)
	case ovLogSources:
		return m.renderSourcePicker(h)
	case ovPicker:
		out := []string{""}
		for i, it := range ov.items {
			line := "  " + it
			if i == ov.sel {
				line = sgr(fit(line, m.w), reverse)
			}
			out = append(out, line)
		}
		return out
	}
	return nil
}

// list renders a header and rows with the selection in reverse video,
// scrolled so the selection is visible.
func (m *model) list(h int, header string, rows []string, sel int) []string {
	out := []string{sgr(fit(header, m.w), bold)}
	n := max(h-1, 1)
	top := max(0, sel-n+1)
	for i := top; i < len(rows) && i < top+n; i++ {
		if i == sel {
			out = append(out, sgr(fit(clean(rows[i]), m.w), reverse))
		} else {
			out = append(out, rows[i])
		}
	}
	return out
}

func (m *model) renderContexts(h int) []string {
	if len(m.contexts) == 0 {
		return []string{"", "  No contexts in the kubeconfig files."}
	}
	nameW, shortW := 7, 5
	for _, c := range m.contexts {
		nameW = max(nameW, width(c.Name))
		shortW = max(shortW, width(c.Short))
	}
	rows := make([]string, len(m.contexts))
	for i, c := range m.contexts {
		info := c.Server
		switch {
		case c.Error != nil:
			info = sgr(oneLine(c.Error.Message), red)
		case c.AuthMessage != "":
			info = sgr(c.AuthMessage, yellow)
		}
		tabs := 0
		for _, t := range m.tabs {
			if t.context == c.Name {
				tabs++
			}
		}
		mark := " "
		if tabs > 0 {
			mark = "*"
		}
		rows[i] = fmt.Sprintf("%s %s %s %s %-12s %s", mark, clusterMarker(c.State), fit(c.Name, nameW), fit(c.Short, shortW), c.State, info)
	}
	return m.list(h, fmt.Sprintf("    %s %s %-12s %s", fit("CONTEXT", nameW), fit("SHORT", shortW), "STATE", "SERVER / STATUS"), rows, m.ov.sel)
}

func (m *model) renderPortForwards(h int) []string {
	if len(m.pfs) == 0 {
		return []string{"", "  No port-forwards. shift-f on a pod or service starts one."}
	}
	rows := make([]string, len(m.pfs))
	for i, pf := range m.pfs {
		addr := pf.Spec.Address
		if addr == "" {
			addr = "127.0.0.1"
		}
		local := fmt.Sprintf("%s:%d", addr, pf.LocalPort)
		if pf.LocalPort == 0 {
			local = "-"
		}
		state := string(pf.State)
		switch pf.State {
		case api.PFActive:
			state = sgr(state, green)
		case api.PFFailed:
			state = sgr(state, red)
		default:
			state = sgr(state, yellow)
		}
		target := pf.Spec.Target.Context + " " + strings.TrimSuffix(pf.Spec.Target.GVR.Resource, "s") + "/" + nsName(pf.Spec.Target)
		errText := ""
		if pf.Error != nil {
			errText = sgr(oneLine(pf.Error.Message), red)
		}
		rows[i] = fmt.Sprintf("  %-22s %s:%-6d %-14s %-24s %s %s", local, "remote", pf.Spec.RemotePort, state, pf.Pod, target, errText)
	}
	return m.list(h, "  LOCAL ADDRESS          REMOTE        STATE          POD                      TARGET", rows, m.ov.sel)
}

func (m *model) renderDrain(h int) []string {
	d := m.drain
	if d == nil {
		return nil
	}
	status := sgr("running", yellow)
	if d.Done {
		status = sgr("done", green)
		if d.Error != nil {
			status = sgr("failed: "+oneLine(d.Error.Message), red)
		}
	}
	out := []string{"", "  Node " + sgr(d.Node, bold) + ": " + status, ""}
	for _, p := range d.Pods {
		st := p.State
		switch st {
		case "Evicted":
			st = sgr(st, green)
		case "Failed", "Blocked":
			st = sgr(st, red)
		case "Skipped":
			st = sgr(st, "90")
		default:
			st = sgr(st, yellow)
		}
		out = append(out, fmt.Sprintf("  %-50s %-10s %s", p.Namespace+"/"+p.Pod, st, clean(p.Message)))
	}
	if len(d.Pods) == 0 {
		out = append(out, "  No pods on the node.")
	}
	return out
}

type keyHelp struct{ key, desc string }

func (m *model) renderHelp(h int) []string {
	var g api.GVR
	if p := m.page(); p != nil {
		if p.kind == pageTable {
			g = p.spec.GVR
			if p.rkind.GVR.Resource != "" {
				g = p.rkind.GVR
			}
		}
		switch p.kind {
		case pageLogs:
			keys := []keyHelp{
				{"j k g G ctrl-f ctrl-b", "scroll; scrolling to the top loads the full log"},
				{"/", "filter the whole log: regex, ! keeps the lines that do not match; esc clears it"},
				{"s", "toggle autoscroll"}, {"w", "toggle wrap"}, {"t", "toggle timestamps"},
				{"0 1 2-6", "tail, head, the last 1m 5m 15m 30m 1h"},
			}
			if p.log.workload {
				keys = append(keys, keyHelp{"shift-p", "choose the pods and containers to show"})
			} else {
				keys = append(keys, keyHelp{"a", "all containers in one stream"})
			}
			keys = append(keys, keyHelp{"ctrl-s", "save the log to a file in the current directory"},
				keyHelp{"o", "open the full log in $PAGER"}, keyHelp{"esc", "back"})
			title := "Logs"
			if p.log.workload {
				title = "Logs of a workload: every container of its pods, merged by time; ctrl-s and o leave out deleted pods"
			}
			return helpLines(title, keys)
		case pageYAML:
			return helpLines("Detail", []keyHelp{
				{"j k g G ctrl-f ctrl-b", "move the line cursor"},
				{"enter", "open the object linked under the cursor, fold or expand a section or text, open a whole list, or run the action under the cursor"},
				{"left right", "choose among several links on the cursor line"},
				{"c", "copy the text block or secret value under the cursor"},
				{"x", "reveal or hide the secret value under the cursor, or every value on the Data title"},
				{"shift-j", "open the owner"}, {"ctrl-l", "roll back to the ReplicaSet under the cursor"},
				{"l", "logs of all the pods of a workload, merged"},
				{"t s", "the keys the Actions section lists, such as trigger and suspend or resume for a CronJob"},
				{"/ n N", "search, next and previous match"}, {"ctrl-s", "save the YAML to a file"},
				{"e", "edit in $EDITOR"}, {"esc", "back"},
			})
		case pageContainers:
			return helpLines("Containers", []keyHelp{
				{"enter l", "logs"}, {"p", "previous container logs"}, {"s", "shell"},
				{"a", "attach to the main process"}, {"shift-f", "port-forward"}, {"y", "pod detail"}, {"esc", "back"},
			})
		}
	}
	keys := []keyHelp{
		{"j k arrows g G ctrl-f ctrl-b", "move the selection"},
		{"/", "filter: regex, /!x hides matches, /-l <selector> sets a label selector; esc clears"},
		{"shift-n shift-a shift-s", "sort by name, age, status; again reverses"},
		{"shift-left shift-right shift-o", "move the column cursor, sort by its column"},
		{"0 1-9", "all namespaces, favourite namespaces"},
		{"ctrl-z", "faults only"}, {"w", "hide or show wide columns"},
		{"space ctrl-space ctrl-\\", "mark, mark a range, clear marks"},
	}
	switch drillKind(g) {
	case "pods":
		keys = append(keys, keyHelp{"enter", "show the pods"})
	case "jobs":
		keys = append(keys, keyHelp{"enter", "show the jobs"})
	default:
		if isPod(g) {
			keys = append(keys, keyHelp{"enter", "show the containers"})
		} else {
			keys = append(keys, keyHelp{"enter", "show the detail"})
		}
	}
	keys = append(keys, keyHelp{"y", "detail with YAML, live"}, keyHelp{"shift-j", "open the owner"}, keyHelp{"e", "edit in $EDITOR"},
		keyHelp{"ctrl-d", "delete the selected or marked objects"})
	switch {
	case isPod(g):
		keys = append(keys, keyHelp{"ctrl-k", "kill (delete with grace period 0)"}, keyHelp{"l p", "logs, previous container logs"},
			keyHelp{"s", "shell"}, keyHelp{"x", "evict"}, keyHelp{"shift-f", "port-forward"})
	case isNode(g):
		keys = append(keys, keyHelp{"r", "drain"}, keyHelp{"c u", "cordon, uncordon"})
	case isService(g):
		keys = append(keys, keyHelp{"shift-f", "port-forward"})
	case isSecret(g):
		keys = append(keys, keyHelp{"x", "decode"})
	case isCronJob(g):
		keys = append(keys, keyHelp{"t", "trigger a job now"}, keyHelp{"s", "suspend or resume"})
	case isReplicaSet(g):
		keys = append(keys, keyHelp{"ctrl-l", "roll the deployment back to this template"})
	}
	if hasWorkloadLog(g) {
		keys = append(keys, keyHelp{"l", "logs of all its pods, merged"})
	}
	if canScale(g) {
		keys = append(keys, keyHelp{"s", "scale"})
	}
	if canRestart(g) {
		keys = append(keys, keyHelp{"r", "restart"})
	}
	keys = append(keys,
		keyHelp{"esc", "back one level"},
		keyHelp{"ctrl-r", "retry the connection now"},
		keyHelp{"ctrl-t ctrl-w [ ] alt-1..9", "open, close, cycle, jump to tabs"},
		keyHelp{":<kind> [ns]", "switch kind, with completion"},
		keyHelp{":ctx [name]  :ns <name|all>", "contexts, namespace filter"},
		keyHelp{":pf  :create  :config  :q", "port-forwards, create, edit config, quit"},
	)
	title := "Keys"
	if g.Resource != "" {
		title = "Keys for " + g.Resource
	}
	return helpLines(title, keys)
}

func helpLines(title string, keys []keyHelp) []string {
	out := []string{"", "  " + sgr(title, bold)}
	for _, k := range keys {
		out = append(out, fmt.Sprintf("  %-32s %s", sgr(k.key, cyan), k.desc))
	}
	return out
}
