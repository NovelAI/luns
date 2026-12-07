package tui

import (
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// The overview sections that core builds for every detail are rendered here,
// generically by section kind, above the YAML.

// textFoldLines is the number of lines a long text block shows while folded.
const textFoldLines = 5

// folded reports whether the fold with this key is closed. byDefault is its
// state until the user toggles it.
func (x *detailExtras) folded(key string, byDefault bool) bool {
	return byDefault != x.toggled[key]
}

// sectionHeader is the title line of a section; Enter on it folds or
// expands the section.
func sectionHeader(title, key string, folded bool, count int) dline {
	s := sgr(title, bold, blue)
	if folded {
		s += sgr(fmt.Sprintf("  (%d, enter expands)", count), gray)
	}
	return dline{text: s, fold: key}
}

func (m *model) overviewLines(p *page, x *detailExtras) []dline {
	var out []dline
	for i := range p.detail.Overview {
		sec := &p.detail.Overview[i]
		switch sec.Kind {
		case api.SectionRelated:
			if s := x.sub("rel/" + sec.Title); s != nil {
				out = append(out, m.subviewLines(s, x)...)
			}
			continue
		case api.SectionUsedBy:
			out = append(out, m.usedByLines(x, sec.Title)...)
			continue
		}
		key := "sec/" + sec.Title
		title := sec.Title
		var body []dline
		switch sec.Kind {
		case api.SectionOwners:
			if sec.Owners != nil {
				body = m.ownerLines(x, sec.Owners)
			}
		case api.SectionUsage:
			if sec.Usage != nil {
				body = m.usageLines(x, sec.Usage)
			}
		case api.SectionEnv:
			if sec.Env != nil {
				body = m.envLines(x, sec.Env)
			}
		case api.SectionSecret:
			if sec.Secret != nil {
				body = m.secretLines(x, sec.Secret)
				title += " (" + sec.Secret.Type + ")"
			}
		case api.SectionActions:
			body = m.actionLines(sec.Actions)
		case api.SectionFields:
			body = m.fieldLines(sec.Fields)
		case api.SectionTable:
			if sec.Table != nil {
				body = m.overviewTable(sec.Table)
			}
		case api.SectionLabels:
			body = m.labelLines(sec.Labels)
		case api.SectionText:
			body = m.textLines(x, sec.Title, sec.Texts)
		}
		count := len(body)
		switch sec.Kind {
		case api.SectionLabels:
			count = len(sec.Labels)
		case api.SectionText:
			count = len(sec.Texts)
		case api.SectionEnv:
			if sec.Env != nil {
				count = len(sec.Env.Containers)
			}
		case api.SectionSecret:
			if sec.Secret != nil {
				count = len(sec.Secret.Keys)
			}
		case api.SectionTable:
			count = max(count-1, 0)
		}
		folded := x.folded(key, sec.Collapsed)
		head := sectionHeader(title, key, folded, count)
		head.secret = sec.Secret
		out = append(out, head)
		if !folded {
			out = append(out, body...)
		}
		out = append(out, dline{})
	}
	return out
}

// linkLabel names a linked object for the view line, such as "service ns/web".
func (m *model) linkLabel(ref api.ObjectRef) string {
	return m.singular(ref.GVR) + " " + nsName(ref)
}

// valueText renders a field value or table cell: a timestamp as its age,
// with the absolute time when long is set, a status class in its colour,
// and a link underlined.
func (m *model) valueText(text string, class api.StatusClass, link *api.ObjectRef, t *time.Time, long bool) string {
	s := clean(text)
	if t != nil {
		age := core.FormatAge(*t, m.now) + " ago"
		if long {
			s = age + " (" + t.UTC().Format(time.RFC3339) + ")"
		} else {
			s = age
		}
	}
	var codes []string
	if c := statusColor(class); c != "" {
		codes = append(codes, c)
	}
	if link != nil {
		codes = append(codes, "4")
	}
	return sgr(s, codes...)
}

func (m *model) fieldLines(fields []api.OverviewField) []dline {
	w := 0
	for _, f := range fields {
		w = max(w, width(f.Label))
	}
	w = min(w, 30)
	out := make([]dline, 0, len(fields))
	for _, f := range fields {
		l := dline{text: "  " + fit(clean(f.Label), w) + "  " + m.valueText(f.Value, f.Class, f.Link, f.Time, true)}
		if f.Link != nil {
			l.links = []dlink{{m.linkLabel(*f.Link), *f.Link}}
		}
		out = append(out, l)
	}
	return out
}

// cellOut is one table cell as drawn: its plain text and its SGR codes.
type cellOut struct {
	text  string
	codes []string
}

// tableLines aligns a header and rows of cells into indented lines. The
// last column is not padded, so long messages run to the screen edge.
func tableLines(head []string, rows [][]cellOut) []string {
	widths := make([]int, len(head))
	for j, h := range head {
		widths[j] = width(h)
	}
	for _, r := range rows {
		for j, c := range r {
			if j < len(widths) {
				widths[j] = max(widths[j], min(width(c.text), 60))
			}
		}
	}
	line := func(cells []cellOut, header bool) string {
		var b strings.Builder
		b.WriteString("  ")
		for j, c := range cells {
			if j > 0 {
				b.WriteString("  ")
			}
			text := c.text
			if j < len(cells)-1 {
				text = fit(text, widths[j])
			}
			if header {
				b.WriteString(text)
			} else {
				b.WriteString(sgr(text, c.codes...))
			}
		}
		return strings.TrimRight(b.String(), " ")
	}
	hc := make([]cellOut, len(head))
	for j, h := range head {
		hc[j] = cellOut{text: h}
	}
	out := []string{line(hc, true)}
	for _, r := range rows {
		out = append(out, line(r, false))
	}
	return out
}

func (m *model) overviewTable(t *api.OverviewTable) []dline {
	head := make([]string, len(t.Columns))
	for j, c := range t.Columns {
		head[j] = strings.ToUpper(c)
	}
	rows := make([][]cellOut, len(t.Rows))
	links := make([][]dlink, len(t.Rows))
	for i, r := range t.Rows {
		rows[i] = make([]cellOut, len(head))
		for j := range head {
			if j >= len(r) {
				continue
			}
			c := r[j]
			text := clean(c.Text)
			if c.Time != nil {
				text = core.FormatAge(*c.Time, m.now) + " ago"
			}
			var codes []string
			if col := statusColor(c.Class); col != "" {
				codes = append(codes, col)
			}
			if c.Link != nil {
				codes = append(codes, "4")
				links[i] = append(links[i], dlink{m.linkLabel(*c.Link), *c.Link})
			}
			rows[i][j] = cellOut{text, codes}
		}
	}
	lines := tableLines(head, rows)
	out := []dline{{text: lines[0]}}
	for i := range rows {
		out = append(out, dline{text: lines[i+1], links: links[i]})
	}
	return out
}

// labelLines draws key=value items, wrapped to the screen width.
func (m *model) labelLines(kv []api.KeyValue) []dline {
	w := m.w
	if w <= 0 {
		w = 80
	}
	var out []dline
	cur := ""
	for _, e := range kv {
		item := clean(e.Key)
		if e.Value != "" {
			item += "=" + clean(e.Value)
		}
		item = sgr(item, cyan)
		switch {
		case cur == "":
			cur = "  " + item
		case width(cur)+2+width(item) > w:
			out = append(out, dline{text: cur})
			cur = "  " + item
		default:
			cur += "  " + item
		}
	}
	if cur != "" {
		out = append(out, dline{text: cur})
	}
	return out
}

// textLines draws each text block as a name line and its value. A value
// longer than textFoldLines shows folded; Enter on the name line or the
// fold line expands it, and c copies the block.
func (m *model) textLines(x *detailExtras, title string, blocks []api.TextBlock) []dline {
	var out []dline
	for i := range blocks {
		b := &blocks[i]
		key := "text/" + title + "/" + b.Name
		name := dline{text: "  " + sgr(clean(b.Name), bold), copy: b}
		if b.Binary {
			name.text += sgr(fmt.Sprintf("  binary, %d bytes", b.Size), gray)
			out = append(out, name)
			continue
		}
		lines := strings.Split(strings.TrimRight(b.Text, "\n"), "\n")
		long := len(lines) > textFoldLines
		folded := long && x.folded(key, true)
		if long {
			name.fold = key
		}
		name.text += sgr(fmt.Sprintf("  %d bytes", b.Size), gray)
		out = append(out, name)
		shown := lines
		if folded {
			shown = lines[:textFoldLines]
		}
		for _, l := range shown {
			out = append(out, dline{text: "    " + l, raw: true, copy: b})
		}
		switch {
		case folded:
			out = append(out, dline{text: "    " + sgr(fmt.Sprintf("… %d more lines, enter expands", len(lines)-textFoldLines), gray), fold: key, copy: b})
		case long:
			out = append(out, dline{text: "    " + sgr("enter folds", gray), fold: key, copy: b})
		}
	}
	return out
}

// usageText describes one reference, such as "env MODE key mode in app".
func usageText(u api.Usage) string {
	parts := []string{string(u.Kind)}
	if u.Name != "" {
		parts = append(parts, u.Name)
	}
	if u.Key != "" {
		parts = append(parts, "key "+u.Key)
	}
	if u.Container != "" {
		parts = append(parts, "in "+u.Container)
	}
	return strings.Join(parts, " ")
}

// usedByLines lists the pods and workloads that reference the object, each
// with its usages and its owner, both of which Enter opens. A kind that
// could not be listed shows its error in place.
func (m *model) usedByLines(x *detailExtras, title string) []dline {
	key := "sec/" + title
	var body []dline
	switch {
	case x.usedByErr != "":
		body = append(body, dline{text: "  " + sgr(x.usedByErr, red)})
	case x.usedBy == nil:
		body = append(body, dline{text: "  " + sgr("loading…", gray)})
	default:
		r := x.usedBy
		rows := make([][]cellOut, len(r.Entries))
		links := make([][]dlink, len(r.Entries))
		for i, e := range r.Entries {
			us := make([]string, len(e.Usages))
			for j, u := range e.Usages {
				us[j] = usageText(u)
			}
			owner := ""
			links[i] = []dlink{{m.linkLabel(e.Ref), e.Ref}}
			if o := e.Owner; o != nil {
				owner = o.Kind + " " + o.Ref.Name
				if o.Resolved {
					links[i] = append(links[i], dlink{m.linkLabel(o.Ref), o.Ref})
				}
			}
			rows[i] = []cellOut{{text: e.Kind}, {text: clean(e.Ref.Name), codes: []string{"4"}}, {text: clean(strings.Join(us, ", "))}, {text: clean(owner)}}
		}
		if len(rows) > 0 {
			lines := tableLines([]string{"KIND", "NAME", "USAGES", "OWNER"}, rows)
			body = append(body, dline{text: lines[0]})
			for i := range rows {
				body = append(body, dline{text: lines[i+1], links: links[i]})
			}
		} else if len(r.Errors) == 0 {
			body = append(body, dline{text: "  " + sgr("none", gray)})
		}
		for _, e := range r.Errors {
			what := strings.ToLower(string(e.Error.Kind))
			if e.Error.Kind != api.ErrForbidden {
				what += ": " + oneLine(e.Error.Message)
			}
			body = append(body, dline{text: "  " + sgr(e.Kind+": "+what, yellow)})
		}
	}
	count := 0
	if x.usedBy != nil {
		count = len(x.usedBy.Entries)
	}
	folded := x.folded(key, false)
	out := []dline{sectionHeader(title, key, folded, count)}
	if !folded {
		out = append(out, body...)
	}
	return append(out, dline{})
}

// ownerLines lists the owner references. The controlling owner continues
// with its own owners up to the top once OwnerChain has loaded, each level
// indented, and every resolved owner is a link.
func (m *model) ownerLines(x *detailExtras, s *api.OwnersSection) []dline {
	var out []dline
	line := func(depth int, o api.OwnerRef) {
		l := dline{text: "  " + strings.Repeat("  ", depth) + o.Kind + " " + nsName(o.Ref)}
		if !o.Controller && depth == 0 {
			l.text += sgr("  (not controller)", gray)
		}
		if o.Resolved {
			l.links = []dlink{{m.linkLabel(o.Ref), o.Ref}}
		} else {
			l.text += sgr("  (kind not served by the cluster)", gray)
		}
		out = append(out, l)
	}
	for _, o := range s.Owners {
		line(0, o)
		if o.Controller && len(x.chain) > 0 && x.chain[0].UID == o.UID {
			for i, up := range x.chain[1:] {
				line(i+1, up)
			}
		}
	}
	switch {
	case x.chainErr != "":
		out = append(out, dline{text: "  " + sgr(x.chainErr, red)})
	case !x.chainDone:
		out = append(out, dline{text: "  " + sgr("loading the owner chain…", gray)})
	}
	return out
}

// usageLines shows requests and limits per container with the usage from
// PodMetrics, which loads once when the page opens.
func (m *model) usageLines(x *detailExtras, s *api.UsageSection) []dline {
	rows := [][]string{{"CONTAINER", "CPU REQ", "CPU LIM", "MEM REQ", "MEM LIM", "CPU USED", "MEM USED"}}
	usage := map[string]api.ContainerUsage{}
	if x.metrics != nil {
		for _, c := range x.metrics.Containers {
			usage[c.Name] = c
		}
	}
	var others []string
	for _, r := range s.Containers {
		name := r.Name
		if r.Init {
			name += " (init)"
		}
		cpu, mem := "…", "…"
		switch {
		case r.Init:
			cpu, mem = "-", "-"
		case x.metrics != nil && x.metrics.Available:
			if u, ok := usage[r.Name]; ok {
				cpu, mem = fmt.Sprintf("%dm", u.CPUMilli), humanBytes(u.MemoryBytes)
			} else {
				cpu, mem = "-", "-"
			}
		case x.metrics != nil || x.metricsErr != "":
			cpu, mem = "n/a", "n/a"
		}
		rows = append(rows, []string{name, orDash(r.Requests["cpu"]), orDash(r.Limits["cpu"]), orDash(r.Requests["memory"]), orDash(r.Limits["memory"]), cpu, mem})
		for _, k := range resourceKeys(r) {
			others = append(others, fmt.Sprintf("%s: %s %s / %s", r.Name, k, orDash(r.Requests[k]), orDash(r.Limits[k])))
		}
	}
	var out []dline
	for _, l := range columns(rows) {
		out = append(out, dline{text: "  " + l})
	}
	if len(others) > 0 {
		out = append(out, dline{text: "  " + sgr("other resources (request / limit): "+strings.Join(others, ", "), gray)})
	}
	switch {
	case x.metricsErr != "":
		out = append(out, dline{text: "  " + sgr("Usage unavailable: "+x.metricsErr, yellow)})
	case x.metrics != nil && !x.metrics.Available:
		out = append(out, dline{text: "  " + sgr("Usage unavailable: "+x.metrics.Reason, yellow)})
	}
	return out
}

// resourceKeys lists the resources of a container other than CPU and memory.
func resourceKeys(r api.ContainerResources) []string {
	seen := map[string]bool{}
	for _, m := range []map[string]string{r.Requests, r.Limits} {
		for k := range m {
			if k != "cpu" && k != "memory" {
				seen[k] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// envColors are the colours of environment variable names, chosen per name prefix.
var envColors = []string{"91", "92", "93", "94", "95", "96"}

// envColor returns the colour of a variable name: names that share the part
// before the first "_" share a colour, as in the GUI. A name without such a
// prefix has none.
func envColor(name string) string {
	i := strings.Index(name, "_")
	if i <= 0 {
		return ""
	}
	h := fnv.New32a()
	h.Write([]byte(name[:i]))
	return envColors[h.Sum32()%uint32(len(envColors))]
}

// envLines lists each container's variables. The section's spec-only
// environment shows until PodEnv has resolved ConfigMap values and expanded
// the envFrom sources. Secret values are masked until x reveals them, and
// ConfigMap and Secret references link to their objects.
func (m *model) envLines(x *detailExtras, s *api.EnvSection) []dline {
	var out []dline
	if x.envErr != "" {
		out = append(out, dline{text: "  " + sgr(x.envErr, red)})
	}
	for _, ce := range s.Containers {
		if r, ok := x.env[ce.Container]; ok {
			ce = r
		}
		head := "  container " + sgr(clean(ce.Container), bold)
		if ce.Init {
			head += sgr(" (init)", gray)
		}
		out = append(out, dline{text: head})
		for _, ef := range ce.EnvFrom {
			t := fmt.Sprintf("    envFrom %s %s", strings.ToLower(string(ef.Source)), clean(ef.Name))
			if ce.Resolved {
				t += fmt.Sprintf(": %d keys", ef.Keys)
			}
			if ef.Prefix != "" {
				t += ", prefix " + clean(ef.Prefix)
			}
			if ef.Error != nil {
				t += "  " + sgr(oneLine(ef.Error.Message), red)
			}
			l := dline{text: t}
			if ef.Link != nil {
				l.links = []dlink{{m.linkLabel(*ef.Link), *ef.Link}}
			}
			out = append(out, l)
		}
		if len(ce.Vars) == 0 && len(ce.EnvFrom) == 0 {
			out = append(out, dline{text: "    " + sgr("no variables", gray)})
		}
		nameW := 0
		for _, v := range ce.Vars {
			nameW = max(nameW, width(v.Name))
		}
		nameW = min(nameW, 40)
		for i := range ce.Vars {
			v := ce.Vars[i]
			l := dline{}
			value := clean(v.Value)
			switch {
			case v.Source == api.EnvSecret:
				l.reveal = "env/" + ce.Container + "/" + v.Name + "/" + v.RefName + "/" + v.RefKey
				l.envRef = &v
				value = revealedText(x, l.reveal)
			case v.Source == api.EnvConfigMap && !ce.Resolved:
				value = sgr("…", gray)
			}
			name := fit(clean(v.Name), nameW)
			switch c := envColor(v.Name); {
			case v.Overridden:
				name = sgr(name, gray)
			case c != "":
				name = sgr(name, c)
			}
			t := "    " + name + "  " + value
			if v.Source != api.EnvValue && v.Description != "" {
				t += "  " + sgr("("+v.Description+")", gray)
			}
			if v.Overridden {
				t += "  " + sgr("(overridden)", gray)
			}
			if v.Error != nil {
				t += "  " + sgr(oneLine(v.Error.Message), red)
			}
			l.text = t
			if v.Link != nil && !v.EnvFrom {
				l.links = []dlink{{m.linkLabel(*v.Link), *v.Link}}
			}
			out = append(out, l)
		}
	}
	return out
}

// secretLines lists a Secret's keys, masked until x reveals them. Values load
// through SecretData on the first reveal or copy; x on the title reveals all.
func (m *model) secretLines(x *detailExtras, s *api.SecretSection) []dline {
	var out []dline
	if x.secretErr != "" {
		out = append(out, dline{text: "  " + sgr(x.secretErr, red)})
	}
	keyW := 0
	for _, k := range s.Keys {
		keyW = max(keyW, width(k.Key))
	}
	for _, k := range s.Keys {
		key := "secret/" + k.Key
		v := revealedText(x, key)
		_, shown := x.revealed[key]
		switch {
		case k.Binary && shown:
			v = sgr(fmt.Sprintf("(binary, %d bytes, base64) ", k.Size), gray) + v
		case k.Binary:
			v += sgr(fmt.Sprintf("  binary, %d bytes", k.Size), gray)
		case !shown:
			v += sgr(fmt.Sprintf("  %d bytes", k.Size), gray)
		}
		out = append(out, dline{text: "  " + fit(clean(k.Key), min(keyW, 40)) + "  " + v, reveal: key, secret: s})
	}
	if len(s.Keys) == 0 {
		out = append(out, dline{text: "  " + sgr("no keys", gray)})
	}
	return out
}

// actionLines lists the overview actions with their keys; Enter on a line,
// or the key anywhere on the page, runs the action.
func (m *model) actionLines(actions []api.OverviewAction) []dline {
	var out []dline
	for i := range actions {
		a := &actions[i]
		t := "  "
		if a.Key != "" {
			t += sgr(a.Key, bold) + "  "
		}
		label := a.Label
		if a.Style == api.ActionDanger {
			label = sgr(label, red)
		}
		t += label
		if a.State != "" {
			t += sgr("  (now "+strings.ToLower(a.State)+")", gray)
		}
		out = append(out, dline{text: t, action: a})
	}
	return out
}
