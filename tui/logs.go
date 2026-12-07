package tui

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/NovelAI/luns/core/api"
)

// logView is the state of a full-screen log viewer. It holds only the visible
// lines; core keeps the log on disk.
type logView struct {
	id         api.LogID
	container  string
	all        bool
	previous   bool
	follow     bool
	wrap       bool
	timestamps bool
	// window selects the range, as the k9s keys 0 to 6 do: tail, head, then the last 1m to 1h.
	window  int
	status  api.LogStatus
	openErr string
	top     int
	lines   []string
	full    bool
	// filter hides the lines that do not match; total counts the lines shown,
	// which with a filter is the number of matching lines.
	filter string
	total  int

	// workload is set for the merged log of a workload's pods.
	workload bool
	// sources is the pod and container filter chosen in the picker; nil keeps every line.
	sources *api.LogSourceFilter
	// srcs and srcIdx are the sources of the visible lines of a workload log, as core returns them.
	srcs   []api.LogSource
	srcIdx []int
	// numbers holds the log line numbers of the visible lines while a filter is set.
	numbers []int
	// colors keeps the colour of each pod for as long as the viewer is open.
	colors map[string]string
}

// filtered reports whether the viewer pages the lines of a filter rather than the whole log.
func (l *logView) filtered() bool { return l.filter != "" || l.sources != nil }

var logWindows = []struct {
	name    string
	seconds int
}{{"tail", 0}, {"head", 0}, {"1m", 60}, {"5m", 300}, {"15m", 900}, {"30m", 1800}, {"1h", 3600}}

type pagerMsg struct {
	file string
	err  error
}

func (m *model) logOptions(l *logView) api.LogOptions {
	o := api.LogOptions{
		Container: l.container, Previous: l.previous, Timestamps: l.timestamps, Follow: !l.previous,
		AllContainers: l.all, SinceSeconds: logWindows[l.window].seconds,
	}
	if l.workload && l.sources != nil {
		s := *l.sources
		o.Sources = &s
	}
	return o
}

func (m *model) openLog(p *page) {
	l := p.log
	l.openErr = ""
	id, err := m.c.OpenLog(p.ref, m.logOptions(l))
	if err != nil {
		l.openErr = err.Error()
		return
	}
	l.id = id
	l.full = false
	if st, err := m.c.LogStatus(id); err == nil && st.Seq > l.status.Seq {
		l.status = st
		l.assignColors()
	}
	if l.window == 1 {
		// Head: load the whole log and stay at its first line.
		l.full = true
		if err := m.c.LoadFullLog(id); err != nil {
			m.errMsg(err)
		}
	}
	m.readLog(p)
}

func (m *model) closeLog(p *page) {
	if p.log.id != "" {
		m.c.CloseLog(p.log.id)
		p.log.id = ""
	}
}

func (m *model) reopenLog(p *page) {
	m.closeLog(p)
	p.log.top = 0
	m.openLog(p)
}

// logRows is the number of log lines on screen, below the log's note line
// and, in a workload log, the pod line.
func (m *model) logRows(l *logView) int {
	if l.workload {
		return max(m.h-5, 1)
	}
	return max(m.h-4, 1)
}

func (m *model) onLogStatus(st api.LogStatus) {
	for _, t := range m.tabs {
		for _, p := range t.stack {
			// A status read directly when the log opened can be newer than this event.
			if p.kind != pageLogs || p.log.id != st.ID || st.Seq <= p.log.status.Seq {
				continue
			}
			l := p.log
			if st.Pods == nil {
				// Events leave the pods out while they do not change.
				st.Pods = l.status.Pods
			}
			if st.Epoch != l.status.Epoch && st.OldFirstLine > 0 && !l.follow && l.window != 1 {
				// The full log replaced the tail; keep the same lines on screen.
				// The old first line moved to OldFirstLine, and the top line
				// moved at least as far.
				if !l.filtered() {
					l.top += st.OldFirstLine
				} else if len(l.numbers) > 0 {
					l.top = m.filterIndex(l, l.numbers[0]+st.OldFirstLine)
				}
			}
			l.status = st
			l.assignColors()
			if t == m.tab() && p == t.top() {
				m.readLog(p)
			}
		}
	}
}

// filterIndex finds the position of a log line among the lines that the
// filter keeps, by binary search over FilterLog. A line the filter drops
// gives the position of the next kept line.
func (m *model) filterIndex(l *logView, line int) int {
	spec := filterSpec(l.filter)
	head, err := m.c.FilterLog(l.id, spec, 0, 0)
	if err != nil {
		return l.top
	}
	lo, hi := 0, head.Total
	for lo < hi {
		mid := (lo + hi) / 2
		fl, err := m.c.FilterLog(l.id, spec, mid, 1)
		if err != nil || len(fl.Numbers) == 0 {
			return l.top
		}
		if fl.Numbers[0] < line {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// readLog reads the visible lines: a range of the log, or of its matching
// lines when a filter is set.
func (m *model) readLog(p *page) {
	l := p.log
	if l.id == "" {
		return
	}
	n := m.logRows(l)
	if !l.filtered() {
		l.total = l.status.Lines
	}
	read := func() error {
		if l.follow {
			l.top = max(l.total-n, 0)
		}
		l.top = max(0, min(l.top, max(l.total-n, 0)))
		if !l.filtered() {
			ll, err := m.c.LogLines(l.id, l.top, n)
			if err != nil {
				return err
			}
			l.lines, l.srcs, l.srcIdx, l.numbers = ll.Lines, ll.Sources, ll.SourceIndex, nil
			l.assignColors()
			return nil
		}
		// A source filter alone pages FilterLog with an empty query, which keeps
		// every line of the chosen pods and containers.
		fl, err := m.c.FilterLog(l.id, filterSpec(l.filter), l.top, n)
		if err != nil {
			return err
		}
		l.lines, l.srcs, l.srcIdx, l.numbers = fl.Lines, fl.Sources, fl.SourceIndex, fl.Numbers
		l.assignColors()
		changed := fl.Total != l.total
		l.total = fl.Total
		if changed && l.follow {
			return errRetry
		}
		return nil
	}
	if err := read(); err == errRetry {
		_ = read()
	} else if err != nil && l.filtered() {
		m.errMsg(err)
	}
}

// podColors are the bright ANSI colours, which stand out from the normal
// colours that log messages usually use.
var podColors = []string{"91", "92", "93", "94", "95", "96"}

// assignColors gives each pod of a workload log a colour the first time the
// viewer sees it and keeps it while the viewer is open. A hash of the pod
// name picks the first colour to try; the least used colour from there wins,
// so up to six pods always get distinct colours.
func (l *logView) assignColors() {
	if !l.workload {
		return
	}
	if l.colors == nil {
		l.colors = map[string]string{}
	}
	used := map[string]int{}
	for _, c := range l.colors {
		used[c]++
	}
	add := func(name string) {
		if _, ok := l.colors[name]; ok || name == "" {
			return
		}
		h := fnv.New32a()
		h.Write([]byte(name))
		start := int(h.Sum32() % uint32(len(podColors)))
		best := start
		for i := range podColors {
			if j := (start + i) % len(podColors); used[podColors[j]] < used[podColors[best]] {
				best = j
			}
		}
		l.colors[name] = podColors[best]
		used[podColors[best]]++
	}
	for _, p := range l.status.Pods {
		add(p.Name)
	}
	for _, s := range l.srcs {
		add(s.Pod)
	}
}

// showsPod reports whether the source filter keeps the lines of a pod.
func (l *logView) showsPod(name string) bool {
	return l.sources == nil || len(l.sources.Pods) == 0 || slices.Contains(l.sources.Pods, name)
}

// prefixWidth is the width of the source column of a workload log: the
// longest "<short>/<container>" of its pods, so that messages line up.
func (l *logView) prefixWidth() int {
	w := 0
	for _, p := range l.status.Pods {
		for _, c := range p.Containers {
			w = max(w, width(p.Short)+1+width(c))
		}
	}
	for _, s := range l.srcs {
		w = max(w, width(s.Short)+1+width(s.Container))
	}
	return min(w, 40)
}

// podCounts counts the pods of a workload log that exist and those that are gone.
func (l *logView) podCounts() (pods, gone int) {
	for _, p := range l.status.Pods {
		if p.State == api.LogPodGone {
			gone++
		} else {
			pods++
		}
	}
	return
}

var errRetry = fmt.Errorf("retry")

// filterSpec parses a log filter: a case-insensitive regex, inverted with a leading "!".
func filterSpec(text string) api.SearchSpec {
	if rest, ok := strings.CutPrefix(text, "!"); ok {
		return api.SearchSpec{Query: rest, Regex: true, Inverse: true}
	}
	return api.SearchSpec{Query: text, Regex: true}
}

func (m *model) logScroll(p *page, d int) {
	l := p.log
	n := m.logRows(l)
	bottom := max(l.total-n, 0)
	if d < 0 {
		l.follow = false
	}
	l.top = max(0, min(l.top+d, bottom))
	if d > 0 && l.top >= bottom && !l.previous {
		l.follow = true
	}
	if l.top == 0 && d < 0 && l.status.State == api.LogTail && !l.full && l.id != "" {
		l.full = true
		if err := m.c.LoadFullLog(l.id); err != nil {
			m.errMsg(err)
		}
	}
	m.readLog(p)
}

func (m *model) logKey(p *page, key string) (tea.Cmd, bool) {
	l := p.log
	switch key {
	case "s":
		l.follow = !l.follow
		m.readLog(p)
	case "w":
		l.wrap = !l.wrap
	case "t":
		l.timestamps = !l.timestamps
		m.reopenLog(p)
	case "P":
		if !l.workload {
			m.setMsg("shift-p chooses pods in the log of a workload", true)
			return nil, true
		}
		m.openSourcePicker(p)
	case "a":
		if l.workload {
			m.setMsg("a workload log holds every container; shift-p chooses pods and containers", true)
			return nil, true
		}
		if l.previous {
			m.setMsg("all containers applies to current logs only", true)
			return nil, true
		}
		l.all = !l.all
		m.reopenLog(p)
	case "0", "1", "2", "3", "4", "5", "6":
		l.window = int(key[0] - '0')
		l.follow = l.window != 1 && !l.previous
		m.reopenLog(p)
	case "esc":
		if l.filter == "" {
			return nil, false
		}
		l.filter = ""
		l.top = 0
		m.readLog(p)
	case "/":
		m.input("filter (regex, ! keeps the lines that do not match):", l.filter, func(m *model, text string) tea.Cmd {
			if l.id != "" && text != "" {
				if _, err := m.c.FilterLog(l.id, filterSpec(text), 0, 0); err != nil {
					m.errMsg(err)
					return nil
				}
			}
			l.filter, l.top = text, 0
			m.readLog(p)
			if l.filter != "" {
				m.setMsg(fmt.Sprintf("%s matching lines", num(l.total)), false)
			}
			return nil
		})
	case "ctrl+s":
		ref, opts := p.ref, m.logOptions(l)
		opts.Follow = false
		var parts []string
		parts = append(parts, ref.Name)
		switch {
		case l.all:
			parts = append(parts, "all")
		case l.container != "":
			parts = append(parts, l.container)
		}
		parts = append(parts, time.Now().Format("20060102-150405"))
		if l.previous {
			parts = append(parts, "previous")
		}
		dir, _ := os.Getwd()
		path := filepath.Join(dir, strings.Join(parts, "-")+".log")
		note := ""
		if _, gone := l.podCounts(); gone > 0 {
			note = "; deleted pods are not in it"
		}
		parent := m.ctx
		m.setMsg("saving log…", false)
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
			defer cancel()
			if err := m.c.DownloadLog(ctx, ref, opts, path); err != nil {
				return messageMsg{err: fmt.Errorf("saving log: %w", err)}
			}
			return messageMsg{text: "saved log to " + path + note}
		}, true
	case "o":
		ref, opts := p.ref, m.logOptions(l)
		opts.Follow = false
		parent := m.ctx
		m.setMsg("fetching the full log…", false)
		return func() tea.Msg {
			f, err := os.CreateTemp("", "luns-log-*.txt")
			if err != nil {
				return pagerMsg{err: err}
			}
			f.Close()
			ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
			defer cancel()
			if err := m.c.DownloadLog(ctx, ref, opts, f.Name()); err != nil {
				os.Remove(f.Name())
				return pagerMsg{err: err}
			}
			return pagerMsg{file: f.Name()}
		}, true
	default:
		return nil, false
	}
	return nil, true
}

func (m *model) onPager(msg pagerMsg) tea.Cmd {
	if msg.err != nil {
		m.errMsg(msg.err)
		return nil
	}
	pager := strings.Fields(m.getenv("PAGER"))
	if len(pager) == 0 {
		pager = []string{"less"}
	}
	cmd := exec.Command(pager[0], append(pager[1:], msg.file)...)
	cmd.Env = m.opts.Env
	file := msg.file
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		os.Remove(file)
		if err != nil {
			return messageMsg{err: fmt.Errorf("pager: %w", err)}
		}
		return nil
	})
}

func (m *model) logViewLine(p *page) string {
	l := p.log
	name := nsName(p.ref)
	switch {
	case l.all:
		name += " [all containers]"
	case l.container != "":
		name += " [" + l.container + "]"
	}
	parts := []string{sgr("Logs", bold), name}
	if l.workload {
		parts[1] = m.singular(p.ref.GVR) + " " + name
		n, gone := l.podCounts()
		pods := fmt.Sprintf("%d pods", n)
		if n == 1 {
			pods = "1 pod"
		}
		if gone > 0 {
			pods += fmt.Sprintf(", %d gone", gone)
		}
		parts = append(parts, pods)
		if s := l.sourcesText(); s != "" {
			parts = append(parts, sgr("showing "+s, magenta))
		}
	}
	if l.previous {
		parts = append(parts, "previous")
	}
	parts = append(parts, num(l.status.Lines)+" lines", "range: "+logWindows[l.window].name)
	if l.follow {
		parts = append(parts, sgr("autoscroll", green))
	} else {
		parts = append(parts, sgr("paused", yellow))
	}
	if l.wrap {
		parts = append(parts, "wrap")
	}
	if l.timestamps {
		parts = append(parts, "timestamps")
	}
	if l.filter != "" {
		parts = append(parts, fmt.Sprintf("filter: /%s (%s matching)", l.filter, num(l.total)))
	}
	return strings.Join(parts, "  ")
}

func (m *model) renderLogs(p *page, h int) []string {
	l := p.log
	if l.openErr != "" {
		return failedPanel("Could not open the log", &api.Error{Message: l.openErr}, nil, m.now)
	}
	st := l.status
	var note string
	switch st.State {
	case api.LogWaiting:
		note = sgr("Waiting for the container to start: "+st.WaitingReason, yellow)
	case api.LogTail:
		note = "Showing the most recent lines. Scroll above the first line to load the full log."
		if h := st.History; h != nil {
			note = fmt.Sprintf("Following every pod. Loading the recent lines of each container: %d of %d.", h.Loaded, h.Total)
		}
	case api.LogFetching:
		note = "Loading the full log…"
	case api.LogComplete:
		note = "Start of the available log."
		if st.RotatedNote != "" {
			note = st.RotatedNote
		}
		if s := logWindows[l.window].seconds; s > 0 {
			note = "Lines from the last " + logWindows[l.window].name + "."
		}
	case api.LogFailed:
		msg := ""
		if st.Error != nil {
			msg = st.Error.Message
		}
		note = sgr("Log failed: "+oneLine(msg), red)
	}
	if st.State != api.LogFailed && st.Error != nil {
		note += "  " + sgr(oneLine(st.Error.Message), red)
	}
	if st.DiskWarning != "" {
		note += "  " + sgr(st.DiskWarning, yellow)
	}
	out := []string{sgr(ansiStrip(note), gray)}
	if st.State == api.LogWaiting || st.State == api.LogFailed {
		out[0] = note
	}
	prefixW := 0
	if l.workload {
		out = append(out, l.podLine(m.w))
		prefixW = l.prefixWidth() + 1
	}
	for i, line := range l.lines {
		line = logLine(line, l.all, l.timestamps)
		prefix := ""
		if l.workload {
			prefix = strings.Repeat(" ", prefixW)
			if i < len(l.srcIdx) && l.srcIdx[i] >= 0 && l.srcIdx[i] < len(l.srcs) {
				s := l.srcs[l.srcIdx[i]]
				prefix = sgr(fit(clean(s.Short+"/"+s.Container), prefixW-1), l.colors[s.Pod]) + " "
			}
		}
		var parts []string
		if l.wrap && m.w > prefixW {
			parts = strings.Split(ansi.Hardwrap(line, m.w-prefixW, true), "\n")
		} else {
			parts = []string{line}
		}
		for j, part := range parts {
			if j > 0 {
				// Wrapped lines continue under the message, not under the prefix.
				prefix = strings.Repeat(" ", prefixW)
			}
			out = append(out, prefix+part+"\x1b[0m")
			if len(out) >= h {
				return out
			}
		}
	}
	if len(l.lines) == 0 && st.State != api.LogFailed {
		switch {
		case l.filter != "":
			out = append(out, "", "  No lines match the filter.")
		case l.sources != nil:
			out = append(out, "", "  No lines from the chosen pods and containers yet.")
		default:
			out = append(out, "", "  No log lines yet.")
		}
	}
	return out
}

// podLine lists the pods of a workload log in their colours, with their
// state. Pods that the source filter hides are grey. When the list does not
// fit in width cells, it counts the pods by state instead.
func (l *logView) podLine(width int) string {
	hint := sgr("   shift-p chooses", gray)
	parts := []string{"pods:"}
	for _, p := range l.status.Pods {
		col := l.colors[p.Name]
		if !l.showsPod(p.Name) {
			col = gray
		}
		s := sgr(clean(p.Short), col)
		switch {
		case p.State == api.LogPodGone:
			s += sgr(" gone", gray)
		case p.Error != nil:
			s += sgr(" error", red)
		case p.Waiting != "":
			s += sgr(" waiting", yellow)
		case p.State == api.LogPodDone:
			s += sgr(" done", gray)
		}
		parts = append(parts, s)
	}
	if len(parts) == 1 {
		parts = append(parts, sgr("none match the selector yet", gray))
	}
	line := strings.Join(parts, "  ") + hint
	if ansi.StringWidth(line) <= width {
		return line
	}
	return l.podSummary() + sgr("   shift-p lists them", gray)
}

// podSummary counts the pods of a workload log by state on one line:
// following, waiting, error, done, and gone, and how many the source filter shows.
func (l *logView) podSummary() string {
	var following, waiting, errs, done, gone, shown int
	for _, p := range l.status.Pods {
		switch {
		case p.State == api.LogPodGone:
			gone++
		case p.State == api.LogPodDone:
			done++
		default:
			following++
		}
		if p.State != api.LogPodGone && p.Waiting != "" {
			waiting++
		}
		if p.Error != nil {
			errs++
		}
		if l.showsPod(p.Name) {
			shown++
		}
	}
	parts := []string{fmt.Sprintf("pods: %d", len(l.status.Pods))}
	add := func(n int, label, col string) {
		if n > 0 {
			parts = append(parts, sgr(fmt.Sprintf("%d %s", n, label), col))
		}
	}
	add(following, "following", green)
	add(waiting, "waiting", yellow)
	add(errs, "error", red)
	add(done, "done", gray)
	add(gone, "gone", gray)
	if l.sources != nil && len(l.sources.Pods) > 0 {
		parts = append(parts, sgr(fmt.Sprintf("%d shown", shown), magenta))
	}
	return strings.Join(parts, "  ")
}

// sourcePicker is the overlay that chooses the pods and containers a workload
// log shows. Its items are the pods, then the container names of all pods.
type sourcePicker struct {
	p          *page
	pods       []string
	containers []string
	off        map[string]bool // "pod/<name>" or "ctr/<name>" when unchecked
	// top is the first screen line shown; it moves only to keep the selection visible.
	top int
}

func (s *sourcePicker) len() int { return len(s.pods) + len(s.containers) }

func (s *sourcePicker) key(i int) string {
	if i < len(s.pods) {
		return "pod/" + s.pods[i]
	}
	return "ctr/" + s.containers[i-len(s.pods)]
}

// openSourcePicker lists the pods of the log status and their containers,
// checked as the current source filter keeps them.
func (m *model) openSourcePicker(p *page) {
	l := p.log
	s := &sourcePicker{p: p, off: map[string]bool{}}
	seen := map[string]bool{}
	for _, lp := range l.status.Pods {
		s.pods = append(s.pods, lp.Name)
		if !l.showsPod(lp.Name) {
			s.off["pod/"+lp.Name] = true
		}
		for _, c := range lp.Containers {
			if !seen[c] {
				seen[c] = true
				s.containers = append(s.containers, c)
			}
		}
	}
	if f := l.sources; f != nil && len(f.Containers) > 0 {
		for _, c := range s.containers {
			s.off["ctr/"+c] = !slices.Contains(f.Containers, c)
		}
	}
	if s.len() == 0 {
		m.setMsg("the log has no pods yet", true)
		return
	}
	m.ov = &overlay{kind: ovLogSources, title: "Pods and containers of " + p.ref.Name, src: s}
}

// sourcePickerKey handles the keys of the picker that the common overlay keys do not.
func (m *model) sourcePickerKey(key string) (tea.Cmd, bool) {
	ov := m.ov
	s := ov.src
	switch key {
	case "space":
		if ov.sel < s.len() {
			k := s.key(ov.sel)
			s.off[k] = !s.off[k]
		}
	case "a":
		clear(s.off)
	case "ctrl+f", "pgdown", "ctrl+d":
		ov.sel = min(ov.sel+max(m.h-6, 1), max(s.len()-1, 0))
	case "ctrl+b", "pgup", "ctrl+u":
		ov.sel = max(ov.sel-max(m.h-6, 1), 0)
	case "enter":
		var f api.LogSourceFilter
		for _, name := range s.pods {
			if !s.off["pod/"+name] {
				f.Pods = append(f.Pods, name)
			}
		}
		for _, c := range s.containers {
			if !s.off["ctr/"+c] {
				f.Containers = append(f.Containers, c)
			}
		}
		if len(f.Pods) == 0 || (len(s.containers) > 0 && len(f.Containers) == 0) {
			m.setMsg("choose at least one pod and one container", true)
			return nil, true
		}
		if len(f.Pods) == len(s.pods) {
			f.Pods = nil
		}
		if len(f.Containers) == len(s.containers) {
			f.Containers = nil
		}
		l := s.p.log
		if l.id != "" {
			if err := m.c.SetLogSources(l.id, f); err != nil {
				m.errMsg(err)
				return nil, true
			}
		}
		l.sources = nil
		if f.Pods != nil || f.Containers != nil {
			l.sources = &f
		}
		l.top = 0
		m.ov = nil
		m.readLog(s.p)
	default:
		return nil, false
	}
	return nil, true
}

func (m *model) renderSourcePicker(h int) []string {
	s := m.ov.src
	l := s.p.log
	pods := map[string]api.LogPod{}
	for _, p := range l.status.Pods {
		pods[p.Name] = p
	}
	shortW := 5
	for _, name := range s.pods {
		shortW = max(shortW, width(clean(pods[name].Short)))
	}
	var lines []string
	selLine := 0
	check := func(i int) string {
		mark := "[x]"
		if s.off[s.key(i)] {
			mark = "[ ]"
		}
		return mark
	}
	checked := 0
	for i := range s.pods {
		if !s.off[s.key(i)] {
			checked++
		}
	}
	where := ""
	if m.ov.sel < len(s.pods) {
		where = fmt.Sprintf(", at %d", m.ov.sel+1)
	}
	lines = append(lines, "  "+sgr("Pods", bold)+sgr(fmt.Sprintf("  %d, %d checked%s", len(s.pods), checked, where), gray))
	for i, name := range s.pods {
		p := pods[name]
		state, col := string(p.State), gray
		switch p.State {
		case api.LogPodFollowing:
			col = green
		case "":
			state = "Removed"
		}
		info := []string{fmt.Sprintf("%s %s  %s  %s", check(i), sgr(fit(clean(p.Short), shortW), l.colors[name]), sgr(fit(state, 9), col), clean(name))}
		if p.Waiting != "" {
			info = append(info, sgr("waiting: "+clean(p.Waiting), yellow))
		}
		if p.Error != nil {
			info = append(info, sgr(oneLine(p.Error.Message), red))
		}
		if i == m.ov.sel {
			selLine = len(lines)
		}
		lines = append(lines, "  "+strings.Join(info, "  "))
	}
	if len(s.containers) > 0 {
		lines = append(lines, "", "  "+sgr("Containers", bold))
	}
	for j, c := range s.containers {
		i := len(s.pods) + j
		if i == m.ov.sel {
			selLine = len(lines)
		}
		lines = append(lines, fmt.Sprintf("  %s %s", check(i), clean(c)))
	}
	// The heading stays on the first line; the rest scrolls.
	rows := max(h-1, 1)
	body := lines[1:]
	sel := selLine - 1
	s.top = min(s.top, sel)
	if sel >= s.top+rows {
		s.top = sel - rows + 1
	}
	s.top = max(0, min(s.top, max(len(body)-rows, 0)))
	out := []string{lines[0]}
	for i := s.top; i < len(body) && len(out) < h; i++ {
		line := ansi.Truncate(body[i], m.w, "…")
		if i == sel {
			line = sgr(fit(ansiStrip(body[i]), m.w), reverse)
		}
		out = append(out, line)
	}
	return out
}

// sourcesText describes the source filter, or "" when it keeps every line.
func (l *logView) sourcesText() string {
	f := l.sources
	if f == nil {
		return ""
	}
	var parts []string
	if len(f.Pods) > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d pods", len(f.Pods), max(len(l.status.Pods), len(f.Pods))))
	}
	if len(f.Containers) > 0 {
		parts = append(parts, "containers "+strings.Join(f.Containers, ","))
	}
	return strings.Join(parts, ", ")
}

var prefixColors = []string{cyan, magenta, green, yellow, blue, "96", "95", "92"}

// logLine prepares a log line for the screen: SGR colour sequences pass
// through, every other escape sequence and control character is removed,
// and with merged containers the container prefix gets a colour per name.
func logLine(s string, all, timestamps bool) string {
	s = sgrOnly(s)
	if !all {
		return s
	}
	start := 0
	if timestamps {
		start = strings.IndexByte(s, ' ') + 1
	}
	if start < len(s) && s[start] == '[' {
		if end := strings.Index(s[start:], "] "); end > 0 {
			name := s[start+1 : start+end]
			h := fnv.New32a()
			h.Write([]byte(name))
			col := prefixColors[h.Sum32()%uint32(len(prefixColors))]
			return s[:start] + sgr(s[start:start+end+1], col) + s[start+end+1:]
		}
	}
	return s
}

// sgrOnly keeps SGR sequences (ESC [ ... m) and removes every other escape
// sequence and control character; tabs become four spaces.
func sgrOnly(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == 0x1b:
			j := i + 1
			if j >= len(s) {
				i = j
				continue
			}
			switch s[j] {
			case '[':
				k := j + 1
				for k < len(s) && (s[k] < 0x40 || s[k] > 0x7e) {
					k++
				}
				if k < len(s) && s[k] == 'm' && validSGR(s[j+1:k]) {
					b.WriteString(s[i : k+1])
				}
				i = k + 1
			case ']', 'P', 'X', '^', '_':
				k := j + 1
				for k < len(s) {
					if s[k] == 0x07 {
						k++
						break
					}
					if s[k] == 0x1b && k+1 < len(s) && s[k+1] == '\\' {
						k += 2
						break
					}
					k++
				}
				i = k
			default:
				k := j
				for k < len(s) && s[k] >= 0x20 && s[k] <= 0x2f {
					k++
				}
				i = k + 1
			}
		case c == '\t':
			b.WriteString("    ")
			i++
		case c < 0x20 || c == 0x7f:
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// validSGR reports whether SGR parameters hold only digits, semicolons, and colons.
func validSGR(params string) bool {
	for i := 0; i < len(params); i++ {
		if c := params[i]; (c < '0' || c > '9') && c != ';' && c != ':' {
			return false
		}
	}
	return true
}
