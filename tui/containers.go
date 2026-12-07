package tui

import (
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/NovelAI/luns/core/api"
)

// podContainer is one row of a pod's container list.
type podContainer struct {
	name     string
	kind     string // init, sidecar, or main
	image    string
	ready    bool
	state    string
	class    api.StatusClass
	restarts int32
	ports    []int
}

// podContainers lists the containers of a pod from its live detail, init containers first.
func podContainers(d *api.Detail) []podContainer {
	if d == nil {
		return nil
	}
	var pod corev1.Pod
	if yaml.Unmarshal([]byte(d.YAML), &pod) != nil {
		return nil
	}
	statuses := map[string]corev1.ContainerStatus{}
	for _, s := range append(append([]corev1.ContainerStatus(nil), pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		statuses[s.Name] = s
	}
	var out []podContainer
	add := func(c corev1.Container, kind string) {
		pc := podContainer{name: c.Name, kind: kind, image: c.Image, state: "Waiting", class: api.StatusPending}
		for _, p := range c.Ports {
			pc.ports = append(pc.ports, int(p.ContainerPort))
		}
		if s, ok := statuses[c.Name]; ok {
			pc.ready, pc.restarts = s.Ready, s.RestartCount
			switch {
			case s.State.Running != nil:
				pc.state, pc.class = "Running", api.StatusOK
			case s.State.Terminated != nil:
				t := s.State.Terminated
				pc.state = "Terminated: " + t.Reason
				pc.class = api.StatusDone
				if t.ExitCode != 0 {
					pc.state = fmt.Sprintf("Terminated: %s (exit %d)", t.Reason, t.ExitCode)
					pc.class = api.StatusError
				}
			case s.State.Waiting != nil:
				pc.state = "Waiting: " + s.State.Waiting.Reason
				if r := s.State.Waiting.Reason; r == "CrashLoopBackOff" || strings.HasSuffix(r, "Error") || r == "ImagePullBackOff" {
					pc.class = api.StatusError
				}
			}
		}
		out = append(out, pc)
	}
	for _, c := range pod.Spec.InitContainers {
		kind := "init"
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			kind = "sidecar"
		}
		add(c, kind)
	}
	for _, c := range pod.Spec.Containers {
		add(c, "main")
	}
	return out
}

func (m *model) containersKey(p *page, key string) (tea.Cmd, bool) {
	cs := podContainers(p.detail)
	if p.sel >= len(cs) {
		return nil, false
	}
	c := cs[p.sel]
	switch key {
	case "enter", "l":
		return m.openLogs(p.ref, c.name, false), true
	case "p":
		return m.openLogs(p.ref, c.name, true), true
	case "s":
		return m.startShell(p.ref, c.name, false), true
	case "a":
		return m.startShell(p.ref, c.name, true), true
	case "F":
		return m.startPortForward(p.ref, c.name), true
	case "y":
		return m.push(newDetail(p.ref, false)), true
	}
	return nil, false
}

func (m *model) renderContainers(p *page, h int) []string {
	if p.detail == nil {
		if p.derr != nil {
			return failedPanel("Could not load "+p.ref.Name, p.derr, nil, m.now)
		}
		return []string{"", "  Loading…"}
	}
	cs := podContainers(p.detail)
	rows := [][]string{{"NAME", "TYPE", "READY", "STATE", "RESTARTS", "PORTS", "IMAGE"}}
	for _, c := range cs {
		ports := make([]string, len(c.ports))
		for i, n := range c.ports {
			ports[i] = strconv.Itoa(n)
		}
		rows = append(rows, []string{c.name, c.kind, strconv.FormatBool(c.ready), c.state, strconv.Itoa(int(c.restarts)), orDash(strings.Join(ports, ",")), c.image})
	}
	lines := columns(rows)
	out := []string{sgr(fit(lines[0], m.w), bold)}
	for i, l := range lines[1:] {
		if i == p.sel {
			out = append(out, sgr(fit(l, m.w), reverse))
			continue
		}
		if col := statusColor(cs[i].class); col != "" {
			// Colour the state column only.
			st := cs[i].state
			if j := strings.Index(l, st); j >= 0 {
				l = l[:j] + sgr(st, col) + l[j+len(st):]
			}
		}
		out = append(out, l)
	}
	if len(cs) == 0 {
		out = append(out, "", "  No containers.")
	}
	return out
}
