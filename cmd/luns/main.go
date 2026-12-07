// luns is the terminal UI for luns.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"k8s.io/klog/v2"

	"github.com/NovelAI/luns/tui"
)

type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(s string) error {
	*l = append(*l, s)
	return nil
}

func main() {
	var kubeconfigs listFlag
	contextName := flag.String("context", "", "open a tab on this context's Pods in addition to the saved tabs")
	configPath := flag.String("config", "", "luns config path (default ~/.config/luns/config.yaml)")
	flag.Var(&kubeconfigs, "kubeconfig", "extra kubeconfig path, added to $KUBECONFIG or ~/.kube/config; repeatable")
	flag.Parse()

	opts := tui.Options{Context: *contextName}
	opts.Core.ConfigPath = *configPath
	if len(kubeconfigs) > 0 {
		opts.Core.Kubeconfigs = append(defaultKubeconfigs(), kubeconfigs...)
	}
	// client-go logs through klog to stderr, which is the TUI's terminal; send it to the log file.
	logFile, err := tui.OpenLog("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "luns:", err)
		os.Exit(1)
	}
	defer logFile.Close()
	opts.Log = logFile
	klog.SetSlogLogger(slog.New(slog.NewTextHandler(logFile, &slog.HandlerOptions{Level: slog.LevelInfo})))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	err = tui.Run(ctx, opts)
	var pe *tui.ErrPanic
	switch {
	case errors.As(err, &pe):
		fmt.Fprintln(os.Stderr, pe.Error())
		os.Exit(2)
	case err != nil:
		fmt.Fprintln(os.Stderr, "luns:", err)
		fmt.Fprintln(os.Stderr, "log:", tui.LogPath(""))
		os.Exit(1)
	}
}

// defaultKubeconfigs is the usual kubeconfig search: the $KUBECONFIG paths, else ~/.kube/config.
func defaultKubeconfigs() []string {
	if v := os.Getenv("KUBECONFIG"); v != "" {
		var out []string
		for _, p := range strings.Split(v, string(os.PathListSeparator)) {
			if p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	home, _ := os.UserHomeDir()
	return []string{home + "/.kube/config"}
}
