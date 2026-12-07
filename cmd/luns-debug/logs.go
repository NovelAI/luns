package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// workloadKinds maps the kind names that logs accepts to workload resources.
var workloadKinds = map[string]api.GVR{
	"deploy": {Group: "apps", Resource: "deployments"}, "deployment": {Group: "apps", Resource: "deployments"}, "deployments": {Group: "apps", Resource: "deployments"},
	"sts": {Group: "apps", Resource: "statefulsets"}, "statefulset": {Group: "apps", Resource: "statefulsets"}, "statefulsets": {Group: "apps", Resource: "statefulsets"},
	"ds": {Group: "apps", Resource: "daemonsets"}, "daemonset": {Group: "apps", Resource: "daemonsets"}, "daemonsets": {Group: "apps", Resource: "daemonsets"},
	"rs": {Group: "apps", Resource: "replicasets"}, "replicaset": {Group: "apps", Resource: "replicasets"}, "replicasets": {Group: "apps", Resource: "replicasets"},
	"job": {Group: "batch", Resource: "jobs"}, "jobs": {Group: "batch", Resource: "jobs"},
}

// logRef parses the target of logs: a pod name, "<kind>/<name>" in the -n
// namespace, or "<kind>/<namespace>/<name>". "pod/" and "po/" name a pod.
func logRef(context, ns, target string) (api.ObjectRef, error) {
	parts := strings.Split(target, "/")
	ref := api.ObjectRef{Context: context, GVR: api.GVR{Resource: "pods"}, Namespace: ns, Name: target}
	if len(parts) == 1 {
		return ref, nil
	}
	if len(parts) > 3 {
		return ref, fmt.Errorf("logs: %q is not <kind>/<name> or <kind>/<namespace>/<name>", target)
	}
	ref.Name = parts[len(parts)-1]
	if len(parts) == 3 {
		ref.Namespace = parts[1]
	}
	switch kind := strings.ToLower(parts[0]); kind {
	case "pod", "pods", "po":
	default:
		gvr, ok := workloadKinds[kind]
		if !ok {
			return ref, fmt.Errorf("logs: unknown kind %q; use deploy, sts, ds, rs, job, or pod", parts[0])
		}
		ref.GVR = gvr
	}
	return ref, nil
}

type logFlags struct {
	all       bool
	summary   time.Duration
	quiet     bool
	fullAfter time.Duration
}

// logSummary tracks what the periodic summary of cmdLogs reports.
type logSummary struct {
	opened    time.Time
	firstLine time.Duration
	pods      []api.LogPod
	last      api.LogStatus
	lastLines int
	lastAt    time.Time
}

// report prints the pods by state, the line rate since the last report, and
// the goroutines and heap of the process, which runs core.
func (s *logSummary) report() {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	now := time.Now()
	rate := float64(s.last.Lines-s.lastLines) / now.Sub(s.lastAt).Seconds()
	s.lastLines, s.lastAt = s.last.Lines, now
	line := fmt.Sprintf("[summary %6.1fs] state %s, %d lines (%.1f/s)", now.Sub(s.opened).Seconds(), s.last.State, s.last.Lines, rate)
	if s.firstLine > 0 {
		line += fmt.Sprintf(", first line after %.2fs", s.firstLine.Seconds())
	}
	if len(s.pods) > 0 {
		states := map[api.LogPodState]int{}
		waiting, errs := 0, 0
		for _, p := range s.pods {
			states[p.State]++
			if p.Waiting != "" {
				waiting++
			}
			if p.Error != nil {
				errs++
			}
		}
		line += fmt.Sprintf(", %d pods (following %d, done %d, gone %d), %d waiting, %d errors",
			len(s.pods), states[api.LogPodFollowing], states[api.LogPodDone], states[api.LogPodGone], waiting, errs)
	}
	line += fmt.Sprintf(", goroutines %d, heap %.1f MiB, sys %.1f MiB", runtime.NumGoroutine(), float64(ms.HeapInuse)/(1<<20), float64(ms.Sys)/(1<<20))
	fmt.Fprintln(os.Stderr, line)
	for _, p := range s.pods {
		if p.Error != nil {
			fmt.Fprintf(os.Stderr, "  error %s: %s\n", p.Name, oneLine(p.Error.Message))
		} else if p.Waiting != "" {
			fmt.Fprintf(os.Stderr, "  waiting %s: %s\n", p.Name, p.Waiting)
		}
	}
}

// cmdLogs prints a log. A workload log prints each line after
// "[<short>/<container>] ". With a summary interval it reports to stderr.
func cmdLogs(ctx context.Context, c *core.Core, ref api.ObjectRef, opts api.LogOptions, f logFlags) error {
	events, cancel := c.Subscribe()
	defer cancel()
	sum := &logSummary{opened: time.Now(), lastAt: time.Now()}
	id, err := c.OpenLog(ref, opts)
	if err != nil {
		return err
	}
	defer c.CloseLog(id)
	printed := 0
	fullRequested := false
	var tick <-chan time.Time
	if f.summary > 0 {
		t := time.NewTicker(f.summary)
		defer t.Stop()
		tick = t.C
		defer sum.report()
	}
	var fullAt <-chan time.Time
	if f.fullAfter > 0 {
		fullAt = time.After(f.fullAfter)
	}
	var fullStart time.Time
	fullBefore := 0
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick:
			sum.report()
		case <-fullAt:
			fullStart, fullBefore = time.Now(), sum.last.Lines
			fmt.Fprintf(os.Stderr, "[full] loading the full log at %d lines\n", fullBefore)
			if err := c.LoadFullLog(id); err != nil {
				fmt.Fprintln(os.Stderr, "[full] error:", err)
			}
		case ev := <-events:
			if ev.Type != api.EvLogStatus || ev.LogStatus.ID != id {
				continue
			}
			st := ev.LogStatus
			if st.Pods != nil {
				// Events leave the pods out while they do not change.
				sum.pods = st.Pods
			}
			if st.Epoch != sum.last.Epoch && !fullStart.IsZero() {
				fmt.Fprintf(os.Stderr, "[full] loaded in %.2fs: %d lines before, %d after, prepended %d, old first line now at %d, state %s\n",
					time.Since(fullStart).Seconds(), fullBefore, st.Lines, st.Prepended, st.OldFirstLine, st.State)
				// The older lines land above the printed ones; keep printing new lines only.
				printed += st.OldFirstLine
			}
			sum.last = *st
			if st.State == api.LogFailed {
				return st.Error
			}
			if st.Error != nil {
				fmt.Fprintln(os.Stderr, "error:", oneLine(st.Error.Message))
			}
			if sum.firstLine == 0 && st.Lines > 0 {
				sum.firstLine = time.Since(sum.opened)
			}
			if f.all && !fullRequested && st.State == api.LogTail {
				fullRequested = true
				_ = c.LoadFullLog(id)
				continue
			}
			if f.all && st.State == api.LogFetching {
				continue
			}
			for printed < st.Lines {
				ll, err := c.LogLines(id, printed, 5000)
				if err != nil {
					return err
				}
				if len(ll.Lines) == 0 {
					break
				}
				if !f.quiet {
					w := bufio.NewWriter(os.Stdout)
					for i, l := range ll.Lines {
						if i < len(ll.SourceIndex) && ll.SourceIndex[i] >= 0 {
							s := ll.Sources[ll.SourceIndex[i]]
							fmt.Fprintf(w, "[%s/%s] ", s.Short, s.Container)
						}
						fmt.Fprintln(w, l)
					}
					w.Flush()
				}
				printed += len(ll.Lines)
			}
			if st.DiskWarning != "" {
				fmt.Fprintln(os.Stderr, "warning:", st.DiskWarning)
			}
			done := !st.Following && (!f.all || st.State == api.LogComplete)
			if ref.GVR.Resource != "pods" {
				// A workload log is done once every pod is.
				done = done && len(sum.pods) > 0 && !slices.ContainsFunc(sum.pods, func(p api.LogPod) bool { return p.State == api.LogPodFollowing })
			}
			if done {
				if st.RotatedNote != "" && f.all {
					fmt.Fprintln(os.Stderr, st.RotatedNote)
				}
				return nil
			}
		}
	}
}
