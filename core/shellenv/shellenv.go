// Package shellenv reads the environment of the user's login shell. A process
// started from Finder or the Dock on macOS does not inherit the login shell
// PATH, so kubeconfig exec plugins referenced by bare name are not found.
package shellenv

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Load runs $SHELL as an interactive login shell, prints its environment with
// `env -0`, and returns it as KEY=VALUE pairs. The shell runs in its own process
// group and is killed when timeout expires.
func Load(ctx context.Context, timeout time.Duration) ([]string, error) {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	markBytes := make([]byte, 8)
	_, _ = rand.Read(markBytes)
	mark := "_LUNS_ENV_" + hex.EncodeToString(markBytes) + "_"
	script := fmt.Sprintf("printf '%%s' '%s'; /usr/bin/env -0; printf '%%s' '%s'", mark, mark)

	var args []string
	switch filepath.Base(shell) {
	case "fish":
		args = []string{"-l", "-i", "-c", "emit fish_prompt; " + script}
	case "tcsh", "csh":
		args = []string{"-l", "-c", script}
	default:
		args = []string{"-l", "-i", "-c", script}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.Command(shell, args...)
	cmd.Env = append(os.Environ(),
		"TERM=dumb",
		"LUNS_RESOLVING_ENVIRONMENT=1",
		"DISABLE_AUTO_UPDATE=true",
		"ZSH_TMUX_AUTOSTARTED=true",
		"ZSH_TMUX_AUTOSTART=false",
		"VSCODE_SHELL_INTEGRATION=",
		"ITERM_SHELL_INTEGRATION_INSTALLED=Yes",
	)
	cmd.Stdin = nil
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", shell, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return nil, fmt.Errorf("%s did not print its environment within %s: %s", shell, timeout, tail(stderr.String()))
	}
	out := stdout.String()
	start := strings.Index(out, mark)
	end := strings.LastIndex(out, mark)
	if start < 0 || end <= start {
		if waitErr != nil {
			return nil, fmt.Errorf("%s failed: %v: %s", shell, waitErr, tail(stderr.String()))
		}
		return nil, errors.New("login shell output had no environment marker: " + tail(stderr.String()))
	}
	body := out[start+len(mark) : end]
	var env []string
	for _, kv := range strings.Split(body, "\x00") {
		if kv == "" || !strings.Contains(kv, "=") {
			continue
		}
		if strings.HasPrefix(kv, "LUNS_RESOLVING_ENVIRONMENT=") || strings.HasPrefix(kv, "TERM=") {
			continue
		}
		env = append(env, kv)
	}
	if len(env) == 0 {
		return nil, errors.New("login shell printed an empty environment")
	}
	return env, nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 2000 {
		s = s[len(s)-2000:]
	}
	return s
}
