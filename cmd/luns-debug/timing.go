package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
)

// timingHandler prints the log records of core that the timing command
// reports, such as pod metrics polls, with the time since start.
type timingHandler struct {
	start time.Time
	mu    *sync.Mutex
	attrs []slog.Attr
}

func (h timingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h timingHandler) Handle(_ context.Context, r slog.Record) error {
	if !strings.HasPrefix(r.Message, "pod metrics") {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%7.2fs   [core] %s", time.Since(h.start).Seconds(), r.Message)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key != "context" {
			fmt.Fprintf(&b, " %s=%v", a.Key, a.Value)
		}
		return true
	})
	h.mu.Lock()
	fmt.Fprintln(os.Stderr, b.String())
	h.mu.Unlock()
	return nil
}

func (h timingHandler) WithAttrs(as []slog.Attr) slog.Handler {
	h.attrs = append(append([]slog.Attr(nil), h.attrs...), as...)
	return h
}

func (h timingHandler) WithGroup(string) slog.Handler { return h }

// cmdTiming measures how long a user waits for first content, and which API
// requests each step makes: connecting and discovery, tables across all
// namespaces, a workload's detail with its related lists and owner chain,
// Used by of a ConfigMap, the workload's merged log, a pod's detail with its
// environment, and a period of idle watching. It only reads from the cluster:
// it opens views, details, and a log, and never changes anything.
func cmdTiming(ctx context.Context, opts core.Options, args []string) error {
	fs := flag.NewFlagSet("timing", flag.ExitOnError)
	ns := fs.String("n", "", "namespace of the workload")
	skipTables := fs.Bool("no-tables", false, "skip the Pods and Deployments tables, so related lists do not share their sources")
	logFor := fs.Duration("log-for", 45*time.Second, "how long to follow the workload log at most; 0 skips the log and the pod detail")
	tables := fs.String("tables", "pods,deployments.apps,services,configmaps,nodes", "tables to open across all namespaces, in order")
	usedBy := fs.String("usedby", "kube-root-ca.crt", "ConfigMap in the workload's namespace to find Used by for; empty skips it")
	idle := fs.Duration("idle", 0, "how long to stay idle with the views open at the end, to see background requests")
	verbose := fs.Bool("requests", false, "print every request")
	closeDetails := fs.Bool("close-details", false, "close each detail and its related lists after its step")
	pos, err := parseInterleaved(fs, args, 2)
	if err != nil {
		return err
	}
	ref, err := logRef(pos[0], *ns, pos[1])
	if err != nil {
		return err
	}
	if ref.GVR.Resource == "pods" {
		return fmt.Errorf("timing: the target must be a workload, such as deploy/<namespace>/<name>")
	}
	start := time.Now()
	var mu sync.Mutex
	opts.Logger = slog.New(timingHandler{start: start, mu: &mu})
	c, err := core.New(opts)
	if err != nil {
		return err
	}
	defer c.Close()
	rt := newReqTracker(c, os.Stderr, *verbose)
	defer rt.summary()
	events, cancel := c.Subscribe()
	defer cancel()
	say := func(format string, a ...any) {
		mu.Lock()
		fmt.Fprintf(os.Stderr, "%7.2fs %s\n", time.Since(start).Seconds(), fmt.Sprintf(format, a...))
		mu.Unlock()
	}
	since := func(t time.Time) string { return fmt.Sprintf("%.2fs", time.Since(t).Seconds()) }
	// wait reads events until pred returns true, or fails after d.
	wait := func(d time.Duration, desc string, pred func(api.Event) bool) error {
		deadline := time.After(d)
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-deadline:
				return fmt.Errorf("timed out after %s waiting for %s", d, desc)
			case ev := <-events:
				if pred(ev) {
					return nil
				}
			}
		}
	}

	if err := c.Connect(ref.Context); err != nil {
		return err
	}
	if err := wait(time.Minute, "the context to connect", func(ev api.Event) bool {
		return ev.Type == api.EvContext && ev.Context.Name == ref.Context && ev.Context.State == api.ClusterReady
	}); err != nil {
		return err
	}
	say("connected to %s", ref.Context)
	rt.step("connect")
	rt.quiet(1500*time.Millisecond, 20*time.Second)
	say("discovery settled")
	rt.step("discovery and permissions")

	// waitViews reports when each view is Synced, with its row count, and when a
	// view that lists in pages loaded its first page.
	type pending struct {
		id       api.ViewID
		label    string
		t        time.Time
		progress []bool
	}
	waitViews := func(views []pending, d time.Duration) error {
		left := map[api.ViewID]pending{}
		for i := range views {
			views[i].progress = []bool{false}
		}
		for _, v := range views {
			left[v.id] = v
		}
		return wait(d, "views to sync", func(ev api.Event) bool {
			if ev.Type != api.EvViewStatus {
				return false
			}
			v, ok := left[ev.ViewStatus.ID]
			if !ok {
				return false
			}
			st := ev.ViewStatus
			if st.State == api.ViewLoading && st.Progress.Loaded > 0 && !v.progress[0] {
				v.progress[0] = true
				say("view %s first page after %s, %d of %d rows", v.label, since(v.t), st.Progress.Loaded, st.Progress.Total)
			}
			switch st.State {
			case api.ViewSynced, api.ViewStale:
				w, _ := c.Window(v.id, 0, 0)
				say("view %s %s after %s, %d rows", v.label, st.State, since(v.t), w.Total)
				delete(left, v.id)
			case api.ViewFailed:
				say("view %s failed after %s: %v", v.label, since(v.t), st.Error)
				delete(left, v.id)
			}
			return len(left) == 0
		})
	}
	openView := func(label string, spec api.ViewSpec) (pending, error) {
		t := time.Now()
		id, err := c.OpenView(spec)
		return pending{id: id, label: label, t: t}, err
	}

	if !*skipTables {
		for _, name := range splitList(*tables) {
			gvr := parseGVR(name)
			label := name + " (all namespaces)"
			v, err := openView(label, api.ViewSpec{Context: ref.Context, GVR: gvr})
			if err != nil {
				return err
			}
			if err := waitViews([]pending{v}, time.Minute); err != nil {
				return err
			}
			rt.quiet(500*time.Millisecond, 5*time.Second)
			rt.step("table " + name)
		}
	}

	// The detail, then its related lists, as a frontend opens them.
	t := time.Now()
	did, err := c.OpenDetail(ref)
	if err != nil {
		return err
	}
	var det *api.Detail
	if err := wait(time.Minute, "the first detail event", func(ev api.Event) bool {
		if ev.Type != api.EvDetail || ev.Detail.ID != did {
			return false
		}
		if ev.Detail.Error != nil {
			say("detail error: %v", ev.Detail.Error)
		}
		det = ev.Detail.Detail
		return det != nil
	}); err != nil {
		return err
	}
	say("detail %s/%s first event after %s, %d overview sections", ref.GVR.Resource, ref.Name, since(t), len(det.Overview))
	var related []pending
	for _, s := range det.Overview {
		if s.Kind != api.SectionRelated || s.Related == nil {
			continue
		}
		v, err := openView("related "+s.Title, s.Related.Spec)
		if err != nil {
			return err
		}
		related = append(related, v)
	}
	if err := waitViews(related, time.Minute); err != nil {
		say("%v", err)
	}
	ownerChain(ctx, c, det, say)
	rt.quiet(500*time.Millisecond, 5*time.Second)
	rt.step("detail " + ref.GVR.Resource + "/" + ref.Name)
	if *closeDetails {
		c.CloseDetail(did)
		for _, v := range related {
			c.CloseView(v.id)
		}
	}

	if *usedBy != "" {
		t = time.Now()
		res, err := c.UsedBy(ctx, api.ObjectRef{Context: ref.Context, GVR: api.GVR{Version: "v1", Resource: "configmaps"}, Namespace: det.Ref.Namespace, Name: *usedBy})
		if err != nil {
			say("used by %s: %v", *usedBy, err)
		} else {
			say("used by configmaps/%s after %s, %d entries", *usedBy, since(t), len(res.Entries))
		}
		rt.step("used by configmaps/" + *usedBy)
	}

	// The merged log: the pod list, the first line, and the history.
	// -log-for 0 skips it and the pod detail.
	if *logFor > 0 {
		t = time.Now()
		lid, err := c.OpenLog(ref, api.LogOptions{Follow: true})
		if err != nil {
			return err
		}
		var podsAt, lineAt time.Duration
		epochs := 0
		end := time.After(*logFor)
		var pod string
		followLog := func() error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-end:
					say("log: stopped after %s", since(t))
					return nil
				case ev := <-events:
					if ev.Type != api.EvLogStatus || ev.LogStatus.ID != lid {
						continue
					}
					st := ev.LogStatus
					if pod == "" && len(st.Pods) > 0 {
						pod = st.Pods[0].Name
					}
					if podsAt == 0 && len(st.Pods) > 0 {
						podsAt = time.Since(t)
						say("log: %d pods listed after %s, %d lines", len(st.Pods), since(t), st.Lines)
					}
					if lineAt == 0 && st.Lines > 0 {
						lineAt = time.Since(t)
						h := ""
						if st.History != nil {
							h = fmt.Sprintf(", history %d of %d containers, %d lines each", st.History.Loaded, st.History.Total, st.History.TailLines)
						}
						say("log: first line after %s, %d lines, epoch %d%s", since(t), st.Lines, st.Epoch, h)
					}
					if st.Epoch > epochs {
						epochs = st.Epoch
						h := ""
						if st.History != nil {
							h = fmt.Sprintf(", %d of %d containers loaded", st.History.Loaded, st.History.Total)
						}
						say("log: history batch %d merged after %s, %d lines, old first line at %d%s", st.Epoch, since(t), st.Lines, st.OldFirstLine, h)
					}
					if st.State == api.LogFailed {
						return st.Error
					}
					if lineAt > 0 && historyDone(st) {
						say("log: history complete after %s, %d lines, state %s", since(t), st.Lines, st.State)
						return nil
					}
				}
			}
		}
		if err := followLog(); err != nil {
			c.CloseLog(lid)
			return err
		}
		c.CloseLog(lid)
		rt.quiet(500*time.Millisecond, 5*time.Second)
		rt.step("workload log")

		// A pod of the workload, as a user opens it from the log or a table: the
		// detail, its related lists, the owner chain, and each container's environment.
		if pod != "" {
			pref := api.ObjectRef{Context: ref.Context, GVR: api.GVR{Version: "v1", Resource: "pods"}, Namespace: det.Ref.Namespace, Name: pod}
			t = time.Now()
			pid, err := c.OpenDetail(pref)
			if err != nil {
				return err
			}
			var pdet *api.Detail
			if err := wait(time.Minute, "the pod detail", func(ev api.Event) bool {
				if ev.Type != api.EvDetail || ev.Detail.ID != pid {
					return false
				}
				pdet = ev.Detail.Detail
				return pdet != nil || ev.Detail.Error != nil
			}); err != nil {
				return err
			}
			if pdet != nil {
				say("pod detail %s first event after %s", pod, since(t))
				var prel []pending
				for _, s := range pdet.Overview {
					if s.Kind == api.SectionRelated && s.Related != nil {
						v, err := openView("pod related "+s.Title, s.Related.Spec)
						if err != nil {
							return err
						}
						prel = append(prel, v)
					}
				}
				var wg sync.WaitGroup
				for _, ct := range pdet.Containers {
					wg.Add(1)
					go func() {
						defer wg.Done()
						if _, err := c.PodEnv(ctx, pref, ct); err != nil {
							say("pod env %s: %v", ct, err)
						}
					}()
				}
				ownerChain(ctx, c, pdet, say)
				wg.Wait()
				say("pod env of %d containers and owner chain after %s", len(pdet.Containers), since(t))
				if err := waitViews(prel, time.Minute); err != nil {
					say("%v", err)
				}
			}
			rt.quiet(500*time.Millisecond, 5*time.Second)
			rt.step("pod detail")
			if *closeDetails {
				c.CloseDetail(pid)
			}
		}

	}

	if *idle > 0 {
		say("idle for %s", *idle)
		select {
		case <-ctx.Done():
		case <-time.After(*idle):
		}
		rt.step(fmt.Sprintf("idle %s", *idle))
	}
	return nil
}

// ownerChain loads the owner chain of a detail with owners, as frontends do.
func ownerChain(ctx context.Context, c *core.Core, det *api.Detail, say func(string, ...any)) {
	for _, s := range det.Overview {
		if s.Kind != api.SectionOwners || s.Owners == nil {
			continue
		}
		t := time.Now()
		chain, err := c.OwnerChain(ctx, s.Owners.Ref)
		say("owner chain of %s after %.2fs, %d levels, err %v", s.Owners.Ref.Name, time.Since(t).Seconds(), len(chain), err)
	}
}

// historyDone reports whether a log status shows every pod's recent history
// loaded. Before M12 it was loaded with the first line.
func historyDone(st *api.LogStatus) bool { return st.History == nil }
