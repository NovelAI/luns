package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

func runAction(ctx context.Context, c *core.Core, cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	ns := fs.String("n", "", "namespace")
	confirm := fs.String("confirm", "", "confirmation text for protected targets")
	container := fs.String("c", "", "container")
	follow := fs.Bool("f", false, "follow")
	previous := fs.Bool("previous", false, "previous container")
	timestamps := fs.Bool("timestamps", false, "timestamps")
	all := fs.Bool("all", false, "print the full available log instead of the tail")
	summary := fs.Duration("summary", 10*time.Second, "logs: print a summary of pods, lines, and resources to stderr at this interval (0 = never)")
	quiet := fs.Bool("quiet", false, "logs: do not print log lines")
	fullAfter := fs.Duration("full-after", 0, "logs: load the full log once after this long and report the result (0 = never)")
	tail := fs.Int("tail", 0, "logs: lines of the initial tail per container (0 = the default, 1000)")
	need := map[string]int{
		"get": 3, "create": 2, "edit": 4, "delete": 3, "scale": 4, "restart": 3, "evict": 2,
		"cordon": 2, "uncordon": 2, "drain": 2, "logs": 2, "exec": 2, "port-forward": 3,
	}
	n, ok := need[cmd]
	if !ok {
		return fmt.Errorf("unknown command %q", cmd)
	}
	pos, err := parseInterleaved(fs, args, n)
	if err != nil {
		return err
	}
	ref := func(res, name string) api.ObjectRef {
		return api.ObjectRef{Context: pos[0], GVR: parseGVR(res), Namespace: *ns, Name: name}
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	switch cmd {
	case "get":
		d, err := c.Get(tctx, ref(pos[1], pos[2]))
		if err != nil {
			return err
		}
		fmt.Print(d.YAML)
	case "create":
		b, err := os.ReadFile(pos[1])
		if err != nil {
			return err
		}
		return applyResult(c.Create(tctx, pos[0], string(b)))
	case "edit":
		b, err := os.ReadFile(pos[3])
		if err != nil {
			return err
		}
		return applyResult(c.Edit(tctx, ref(pos[1], pos[2]), string(b), *confirm))
	case "delete":
		return c.Delete(tctx, ref(pos[1], pos[2]), *confirm)
	case "scale":
		n, err := strconv.Atoi(pos[3])
		if err != nil {
			return err
		}
		return c.Scale(tctx, ref(pos[1], pos[2]), n, *confirm)
	case "restart":
		return c.Restart(tctx, ref(pos[1], pos[2]))
	case "evict":
		return c.Evict(tctx, ref("pods", pos[1]), *confirm)
	case "cordon", "uncordon":
		return c.Cordon(tctx, pos[0], pos[1], cmd == "cordon")
	case "drain":
		return cmdDrain(ctx, c, pos[0], pos[1], *confirm)
	case "logs":
		r, err := logRef(pos[0], *ns, pos[1])
		if err != nil {
			return err
		}
		return cmdLogs(ctx, c, r, api.LogOptions{Container: *container, Follow: *follow, Previous: *previous, Timestamps: *timestamps, TailLines: *tail},
			logFlags{all: *all, summary: *summary, quiet: *quiet, fullAfter: *fullAfter})
	case "exec":
		return cmdExec(ctx, c, ref("pods", pos[1]), *container, pos[2:])
	case "port-forward":
		return cmdPortForward(ctx, c, pos[0], *ns, pos[1], pos[2])
	}
	return nil
}

func applyResult(r api.ApplyResult) error {
	if r.OK {
		fmt.Printf("ok: %s %s/%s resourceVersion=%s\n", r.Result.Kind, r.Result.Ref.Namespace, r.Result.Ref.Name, r.Result.ResourceVersion)
		return nil
	}
	if r.Diff != "" {
		fmt.Fprintln(os.Stderr, "the object changed on the server; diff of server vs yours:")
		fmt.Fprint(os.Stderr, r.Diff)
	}
	if r.Error != nil {
		return r.Error
	}
	return errors.New("apply failed")
}

func cmdDrain(ctx context.Context, c *core.Core, context_, node, confirm string) error {
	events, cancel := c.Subscribe()
	defer cancel()
	id, err := c.Drain(ctx, context_, node, confirm)
	if err != nil {
		return err
	}
	last := map[string]string{}
	for {
		select {
		case <-ctx.Done():
			c.CancelDrain(id)
			return ctx.Err()
		case ev := <-events:
			if ev.Type != api.EvDrain || ev.Drain.ID != id {
				continue
			}
			for _, p := range ev.Drain.Pods {
				k := p.Namespace + "/" + p.Pod
				line := p.State + " " + p.Message
				if last[k] != line {
					last[k] = line
					fmt.Printf("%-50s %s\n", k, line)
				}
			}
			if ev.Drain.Done {
				if ev.Drain.Error != nil {
					return ev.Drain.Error
				}
				fmt.Println("drained", node)
				return nil
			}
		}
	}
}
