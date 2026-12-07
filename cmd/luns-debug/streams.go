package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/term"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

func cmdExec(ctx context.Context, c *core.Core, ref api.ObjectRef, container string, command []string) error {
	events, cancel := c.Subscribe()
	defer cancel()
	fd := int(os.Stdin.Fd())
	cols, rows := 80, 24
	if term.IsTerminal(fd) {
		if w, h, err := term.GetSize(fd); err == nil {
			cols, rows = w, h
		}
		old, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}
		defer term.Restore(fd, old)
	}
	id, err := c.StartExec(ref, container, command, uint16(cols), uint16(rows), func(b []byte) { os.Stdout.Write(b) })
	if err != nil {
		return err
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				_ = c.ExecInput(id, buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			c.CloseExec(id)
			return nil
		case ev := <-events:
			if ev.Type != api.EvExecStatus || ev.ExecStatus.ID != id || ev.ExecStatus.Running {
				continue
			}
			if ev.ExecStatus.Error != nil {
				return ev.ExecStatus.Error
			}
			if ev.ExecStatus.ExitCode != nil && *ev.ExecStatus.ExitCode != 0 {
				return fmt.Errorf("exit code %d", *ev.ExecStatus.ExitCode)
			}
			return nil
		}
	}
}

func cmdPortForward(ctx context.Context, c *core.Core, contextName, ns, target, ports string) error {
	local, remote, ok := strings.Cut(ports, ":")
	if !ok {
		return fmt.Errorf("ports must be local:remote")
	}
	lp, err1 := strconv.Atoi(local)
	rp, err2 := strconv.Atoi(remote)
	if err1 != nil || err2 != nil {
		return fmt.Errorf("bad ports %q", ports)
	}
	ref := api.ObjectRef{Context: contextName, GVR: api.GVR{Resource: "pods"}, Namespace: ns, Name: target}
	if name, ok := strings.CutPrefix(target, "svc/"); ok {
		ref.GVR, ref.Name = api.GVR{Resource: "services"}, name
	}
	events, cancel := c.Subscribe()
	defer cancel()
	id, err := c.StartPortForward(api.PortForwardSpec{Target: ref, LocalPort: lp, RemotePort: rp})
	if err != nil {
		return err
	}
	defer c.StopPortForward(id)
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-events:
			if ev.Type != api.EvPortForward || ev.PortForward.ID != id {
				continue
			}
			pf := ev.PortForward
			line := fmt.Sprintf("%s 127.0.0.1:%d -> %s:%d", pf.State, pf.LocalPort, pf.Pod, rp)
			if pf.Error != nil {
				line += " " + oneLine(pf.Error.Error())
			}
			fmt.Fprintln(os.Stderr, line)
		}
	}
}
