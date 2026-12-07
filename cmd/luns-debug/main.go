// luns-debug is a headless client for luns core, used to check core against
// real clusters and to diagnose problems.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
	"github.com/NovelAI/luns/core/shellenv"
)

const usage = `usage: luns-debug [global flags] <command> [args]

commands:
  contexts                         list kubeconfig contexts
  connect [context...]             connect contexts (all when none given) and print state changes
  list <context> <resource>        list a resource; flags: -n ns1,ns2 -l selector -q search -regex -sort col -desc -watch -limit N
  get <context> <resource> <name>  print an object as YAML; flag: -n namespace
  create <context> <file>          create an object from a YAML file
  edit <context> <resource> <name> <file>  replace an object with a YAML file; flags: -n namespace -confirm text
  delete <context> <resource> <name>       flags: -n namespace -confirm text
  scale <context> <resource> <name> <replicas>  flags: -n namespace -confirm text
  restart <context> <resource> <name>      flag: -n namespace
  evict <context> <name>                   evict a pod; flags: -n namespace -confirm text
  cordon|uncordon <context> <node>
  drain <context> <node>                   flag: -confirm text
  logs <context> <pod|kind/name|kind/ns/name>  flags: -n namespace -c container -f -previous -timestamps -all
                                           -summary 10s -quiet -full-after 30s -tail N; kind is deploy, sts, ds, rs, or job
  exec <context> <pod> [cmd...]            flags: -n namespace -c container
  port-forward <context> <pod|svc/name> <local:remote>  flag: -n namespace
  timing <context> <kind/ns/name>          time connecting, tables, a workload's detail and related lists, Used by,
                                           its merged log, a pod's detail, and idle watching, with the API requests
                                           of each step; read-only; flags: -no-tables -tables list -usedby name
                                           -log-for 45s -idle 60s -requests -close-details

global flags:
`

func main() {
	global := flag.NewFlagSet("luns-debug", flag.ExitOnError)
	verbose := global.Bool("v", false, "debug logging to stderr")
	loginShell := global.Bool("shell-env", false, "load the login shell environment for exec plugins")
	kubeconfig := global.String("kubeconfig", "", "kubeconfig path (default: $KUBECONFIG or ~/.kube/config)")
	configPath := global.String("config", "", "luns config path")
	timeout := global.Duration("timeout", 0, "stop after this long (0 = until interrupted)")
	pageSize := global.Int("page-size", 0, "LIST page size (default: core's)")
	jsonOnly := global.Bool("json", false, "list and watch built-in kinds in JSON instead of protobuf")
	global.Usage = func() { fmt.Fprint(os.Stderr, usage); global.PrintDefaults() }
	_ = global.Parse(os.Args[1:])
	args := global.Args()
	if len(args) == 0 {
		global.Usage()
		os.Exit(2)
	}
	level := slog.LevelWarn
	if *verbose {
		level = slog.LevelDebug
	}
	opts := core.Options{
		ConfigPath: *configPath,
		Logger:     slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})),
	}
	if *kubeconfig != "" {
		opts.Kubeconfigs = []string{*kubeconfig}
	}
	opts.PageSize = *pageSize
	opts.DisableProtobuf = *jsonOnly
	if *loginShell {
		env, err := shellenv.Load(context.Background(), 10*time.Second)
		if err != nil {
			fmt.Fprintln(os.Stderr, "shell environment:", err)
		} else {
			opts.Env = env
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	if args[0] == "timing" {
		// timing creates its own core, with a logger that reports metrics polls.
		if err := cmdTiming(ctx, opts, args[1:]); err != nil {
			fatal(err)
		}
		return
	}
	c, err := core.New(opts)
	if err != nil {
		fatal(err)
	}
	defer c.Close()
	if err := run(ctx, c, args[0], args[1:]); err != nil {
		c.Close()
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func run(ctx context.Context, c *core.Core, cmd string, args []string) error {
	switch cmd {
	case "contexts":
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tCLUSTER\tSERVER\tNAMESPACE")
		for _, ci := range c.Contexts() {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", ci.Name, ci.Cluster, ci.Server, ci.Namespace)
		}
		return tw.Flush()
	case "connect":
		return cmdConnect(ctx, c, args)
	case "list":
		return cmdList(ctx, c, args)
	default:
		return runAction(ctx, c, cmd, args)
	}
}

func cmdConnect(ctx context.Context, c *core.Core, args []string) error {
	events, cancel := c.Subscribe()
	defer cancel()
	want := map[string]bool{}
	for _, a := range args {
		want[a] = true
	}
	if len(args) == 0 {
		c.ConnectAll()
	} else {
		for _, a := range args {
			if err := c.Connect(a); err != nil {
				return err
			}
		}
	}
	start := time.Now()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-events:
			if ev.Type != api.EvContext || (len(want) > 0 && !want[ev.Context.Name]) {
				continue
			}
			ci := ev.Context
			line := fmt.Sprintf("%7.2fs %-30s %-12s", time.Since(start).Seconds(), ci.Name, ci.State)
			if ci.ServerVersion != "" {
				line += " " + ci.ServerVersion
			}
			if ci.AuthMessage != "" {
				line += " " + ci.AuthMessage
			}
			if ci.Error != nil {
				line += " " + oneLine(ci.Error.Error())
			}
			if ci.RetryAt != nil {
				line += fmt.Sprintf(" (retry in %s)", time.Until(*ci.RetryAt).Round(time.Second))
			}
			fmt.Println(line)
		}
	}
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " | ")
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

func parseGVR(s string) api.GVR {
	// Accepts "pods", "deployments.apps", or "apps/v1/deployments".
	parts := strings.Split(s, "/")
	switch len(parts) {
	case 3:
		return api.GVR{Group: parts[0], Version: parts[1], Resource: parts[2]}
	case 2:
		return api.GVR{Version: parts[0], Resource: parts[1]}
	}
	if r, g, ok := strings.Cut(s, "."); ok {
		return api.GVR{Group: g, Resource: r}
	}
	return api.GVR{Resource: s}
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func cmdList(ctx context.Context, c *core.Core, args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	ns := fs.String("n", "", "namespaces, comma separated")
	sel := fs.String("l", "", "label selector")
	q := fs.String("q", "", "search")
	regex := fs.Bool("regex", false, "search is a regular expression")
	sortCol := fs.String("sort", "", "sort column")
	desc := fs.Bool("desc", false, "sort descending")
	watch := fs.Bool("watch", false, "keep running and print changes")
	limit := fs.Int("limit", 40, "rows to print")
	pos, err := parseInterleaved(fs, args, 2)
	if err != nil {
		return err
	}
	events, cancel := c.Subscribe()
	defer cancel()
	id, err := c.OpenView(api.ViewSpec{
		Context: pos[0], GVR: parseGVR(pos[1]), Namespaces: splitList(*ns), LabelSelector: *sel,
		Sort: api.SortSpec{Column: *sortCol, Desc: *desc}, Search: api.SearchSpec{Query: *q, Regex: *regex},
	})
	if err != nil {
		return err
	}
	start := time.Now()
	var status api.ViewStatus
	printed := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-events:
			switch {
			case ev.Type == api.EvViewStatus && ev.ViewStatus.ID == id:
				status = *ev.ViewStatus
				line := fmt.Sprintf("%7.2fs %-11s loaded=%d", time.Since(start).Seconds(), status.State, status.Progress.Loaded)
				if status.Progress.Total > 0 {
					line += fmt.Sprintf("/%d", status.Progress.Total)
				}
				if status.StaleSince != nil {
					line += fmt.Sprintf(" stale for %s", time.Since(*status.StaleSince).Round(time.Second))
				}
				if status.Error != nil {
					line += " " + oneLine(status.Error.Error())
				}
				fmt.Fprintln(os.Stderr, line)
			case ev.Type == api.EvViewChanged && ev.ViewChanged.ID == id:
				if status.State != api.ViewSynced && status.State != api.ViewStale {
					continue
				}
				w, err := c.Window(id, 0, *limit)
				if err != nil {
					return err
				}
				if !printed || !*watch {
					printTable(status.Columns, w)
					printed = true
				} else {
					fmt.Fprintf(os.Stderr, "%7.2fs version=%d rows=%d\n", time.Since(start).Seconds(), w.Version, w.Total)
				}
				if !*watch {
					return nil
				}
			case ev.Type == api.EvContext && ev.Context.Name == pos[0] && ev.Context.AuthMessage != "":
				fmt.Fprintln(os.Stderr, ev.Context.AuthMessage)
			}
		}
	}
}

func printTable(cols []api.Column, w api.Window) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	var hdr []string
	for _, c := range cols {
		if !c.Wide {
			hdr = append(hdr, strings.ToUpper(c.Name))
		}
	}
	fmt.Fprintln(tw, strings.Join(hdr, "\t"))
	now := time.Now()
	for _, r := range w.Rows {
		var cells []string
		for i, cell := range r.Cells {
			if i < len(cols) && cols[i].Wide {
				continue
			}
			cells = append(cells, cellString(cell, now))
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()
	if w.Total > len(w.Rows) {
		fmt.Printf("... %d more rows (%d total)\n", w.Total-len(w.Rows), w.Total)
	}
}

func cellString(c api.Cell, now time.Time) string {
	switch c.Kind {
	case api.CellAge:
		if c.Time == nil {
			return ""
		}
		return core.FormatAge(*c.Time, now)
	case api.CellContainers:
		var b strings.Builder
		for _, cs := range c.Containers {
			switch cs.Class {
			case api.StatusOK:
				b.WriteString("●")
			case api.StatusError:
				b.WriteString("✖")
			case api.StatusDone:
				b.WriteString("○")
			default:
				b.WriteString("◌")
			}
		}
		return b.String()
	}
	return c.Text
}

// parseInterleaved parses flags that may appear before or after n positional arguments.
func parseInterleaved(fs *flag.FlagSet, args []string, n int) ([]string, error) {
	var pos, rest []string
	for i, a := range args {
		if a == "--" {
			args, rest = args[:i], args[i+1:]
			break
		}
	}
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	if len(pos)+len(rest) < n {
		return nil, fmt.Errorf("%s: need %d arguments, got %d", fs.Name(), n, len(pos)+len(rest))
	}
	return append(pos, rest...), nil
}
