package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"sigs.k8s.io/yaml"

	"github.com/NovelAI/luns/core/api"
)

type pfPrefillMsg struct {
	ref   api.ObjectRef
	ports []int
	err   error
}

// startPortForward reads the target's ports to prefill the port prompt,
// only those of one container when container is set.
func (m *model) startPortForward(ref api.ObjectRef, container string) tea.Cmd {
	parent := m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		det, err := m.c.Get(ctx, ref)
		if err != nil {
			return pfPrefillMsg{err: err}
		}
		var obj struct {
			Spec struct {
				Containers []struct {
					Name  string `json:"name"`
					Ports []struct {
						ContainerPort int `json:"containerPort"`
					} `json:"ports"`
				} `json:"containers"`
				Ports []struct {
					Port int `json:"port"`
				} `json:"ports"`
			} `json:"spec"`
		}
		_ = yaml.Unmarshal([]byte(det.YAML), &obj)
		var ports []int
		for _, c := range obj.Spec.Containers {
			if container != "" && c.Name != container {
				continue
			}
			for _, p := range c.Ports {
				ports = append(ports, p.ContainerPort)
			}
		}
		for _, p := range obj.Spec.Ports {
			ports = append(ports, p.Port)
		}
		return pfPrefillMsg{ref: det.Ref, ports: ports}
	}
}

func (m *model) onPFPrefill(msg pfPrefillMsg) tea.Cmd {
	if msg.err != nil {
		m.errMsg(msg.err)
		return nil
	}
	ref := msg.ref
	label := fmt.Sprintf("Port-forward %s %s, local:remote (local 0 picks a free port)", strings.TrimSuffix(ref.GVR.Resource, "s"), nsName(ref))
	initial := "0:"
	if len(msg.ports) > 0 {
		initial += strconv.Itoa(msg.ports[0])
		if len(msg.ports) > 1 {
			strs := make([]string, len(msg.ports))
			for i, p := range msg.ports {
				strs[i] = strconv.Itoa(p)
			}
			label += " [ports " + strings.Join(strs, ", ") + "]"
		}
	}
	m.input(label+":", initial, func(m *model, text string) tea.Cmd {
		local, remote, err := parsePorts(text)
		if err != nil {
			m.errMsg(err)
			return nil
		}
		id, err := m.c.StartPortForward(api.PortForwardSpec{Target: ref, LocalPort: local, RemotePort: remote})
		if err != nil {
			m.errMsg(err)
			return nil
		}
		m.announce[id] = true
		m.setMsg(fmt.Sprintf("starting port-forward to %s:%d…", nsName(ref), remote), false)
		for _, pf := range m.c.PortForwards() {
			if pf.ID == id {
				m.onPortForward(pf)
			}
		}
		return nil
	})
	return nil
}

func parsePorts(s string) (int, int, error) {
	s = strings.TrimSpace(s)
	l, r, ok := strings.Cut(s, ":")
	if !ok {
		l, r = "0", s
	}
	local, err1 := strconv.Atoi(strings.TrimSpace(l))
	remote, err2 := strconv.Atoi(strings.TrimSpace(r))
	if err1 != nil || err2 != nil || local < 0 || local > 65535 || remote <= 0 || remote > 65535 {
		return 0, 0, fmt.Errorf("ports must be local:remote, got %q", s)
	}
	return local, remote, nil
}

func (m *model) removePF(id api.PortForwardID) {
	for i, pf := range m.pfs {
		if pf.ID == id {
			m.pfs = append(m.pfs[:i], m.pfs[i+1:]...)
			return
		}
	}
}

func (m *model) onPortForward(st api.PortForwardStatus) {
	if st.State == api.PFStopped {
		m.removePF(st.ID)
		delete(m.announce, st.ID)
		return
	}
	found := false
	for i := range m.pfs {
		if m.pfs[i].ID == st.ID {
			m.pfs[i] = st
			found = true
		}
	}
	if !found {
		m.pfs = append(m.pfs, st)
	}
	if m.announce[st.ID] {
		switch st.State {
		case api.PFActive:
			delete(m.announce, st.ID)
			m.setMsg(fmt.Sprintf("forwarding 127.0.0.1:%d to %s:%d (:pf lists forwards)", st.LocalPort, st.Pod, st.Spec.RemotePort), false)
		case api.PFFailed:
			delete(m.announce, st.ID)
			msg := "failed"
			if st.Error != nil {
				msg = st.Error.Message
			}
			m.setMsg("port-forward failed: "+oneLine(msg), true)
		}
	}
}
