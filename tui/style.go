package tui

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// The TUI uses only the 16 ANSI colours, so the terminal theme sets the contrast.
const (
	red     = "31"
	green   = "32"
	yellow  = "33"
	blue    = "34"
	magenta = "35"
	cyan    = "36"
	gray    = "90"
	bold    = "1"
	reverse = "7"
)

// sgr wraps s in an SGR sequence and a reset.
func sgr(s string, codes ...string) string {
	if len(codes) == 0 || s == "" {
		return s
	}
	return "\x1b[" + strings.Join(codes, ";") + "m" + s + "\x1b[0m"
}

func width(s string) int { return ansi.StringWidth(s) }

func ansiStrip(s string) string { return ansi.Strip(s) }

// fit truncates or pads s to exactly w cells.
func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if width(s) > w {
		return ansi.Truncate(s, w, "…")
	}
	return s + strings.Repeat(" ", w-width(s))
}

// clean removes control sequences and tabs so text cannot move the cursor.
func clean(s string) string {
	s = ansi.Strip(s)
	s = strings.ReplaceAll(s, "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

func statusColor(c api.StatusClass) string {
	switch c {
	case api.StatusOK:
		return green
	case api.StatusWarn, api.StatusPending:
		return yellow
	case api.StatusError:
		return red
	case api.StatusDone:
		return gray
	}
	return ""
}

func clusterMarker(st api.ClusterState) string {
	switch st {
	case api.ClusterReady:
		return sgr("●", green)
	case api.ClusterConnecting:
		return sgr("◌", yellow)
	case api.ClusterAuthWaiting:
		return sgr("?", yellow)
	case api.ClusterDegraded:
		return sgr("◐", yellow)
	case api.ClusterFailed:
		return sgr("✖", red)
	}
	return sgr("○", gray)
}

// palette holds the xterm default values of the colours a highlight may map to.
var palette = []struct {
	code    string
	r, g, b float64
}{
	{red, 205, 0, 0}, {green, 0, 205, 0}, {yellow, 205, 205, 0}, {blue, 0, 0, 238},
	{magenta, 205, 0, 205}, {cyan, 0, 205, 205},
	{"91", 255, 0, 0}, {"92", 0, 255, 0}, {"93", 255, 255, 0}, {"94", 92, 92, 255},
	{"95", 255, 0, 255}, {"96", 0, 255, 255},
}

// nearestANSI maps a #rrggbb colour to the nearest ANSI colour. Black, white,
// and grey are left out because they vanish on one of the common themes.
func nearestANSI(hex string) string {
	hex = strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(hex) == 3 {
		hex = string([]byte{hex[0], hex[0], hex[1], hex[1], hex[2], hex[2]})
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil || len(hex) != 6 {
		return red
	}
	r, g, b := float64(v>>16&0xff), float64(v>>8&0xff), float64(v&0xff)
	best, bestD := red, math.MaxFloat64
	for _, p := range palette {
		d := (r-p.r)*(r-p.r) + (g-p.g)*(g-p.g) + (b-p.b)*(b-p.b)
		if d < bestD {
			best, bestD = p.code, d
		}
	}
	return best
}

// cellText renders a cell as plain text and returns the colour to use for it.
func cellText(c api.Cell, now time.Time) (string, string) {
	switch c.Kind {
	case api.CellAge:
		if c.Time == nil {
			return "", ""
		}
		return core.FormatAge(*c.Time, now), ""
	case api.CellNumber:
		return strconv.FormatInt(c.Number, 10), ""
	case api.CellStatus:
		return clean(c.Text), statusColor(c.Class)
	case api.CellContainers:
		var b strings.Builder
		worst := api.StatusOK
		for _, cs := range c.Containers {
			switch cs.Class {
			case api.StatusOK:
				b.WriteString("●")
			case api.StatusError:
				b.WriteString("✖")
				worst = api.StatusError
			case api.StatusDone:
				b.WriteString("○")
			default:
				b.WriteString("◌")
				if worst != api.StatusError {
					worst = api.StatusPending
				}
			}
		}
		return b.String(), statusColor(worst)
	}
	return clean(c.Text), ""
}

func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return core.FormatAge(time.Now().Add(-d), time.Now())
}

func num(n int) string {
	s := strconv.Itoa(n)
	if n < 10000 {
		return s
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}
