// fakeplugin is an exec credential plugin for tests.
//
//	fakeplugin token <file>          print the token stored in file
//	fakeplugin slow <duration> <file> sleep, then print the token
//	fakeplugin hang                  print to stderr and never exit
//	fakeplugin fail                  print to stderr and exit 3
//
// Extra arguments such as "oidc-login" are ignored, so tests can trigger
// luns's interactive plugin detection.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	var args []string
	for _, a := range os.Args[1:] {
		if a != "oidc-login" && a != "get-token" {
			args = append(args, a)
		}
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: fakeplugin mode ...")
		os.Exit(2)
	}
	switch args[0] {
	case "token":
		printToken(args[1])
	case "slow":
		d, _ := time.ParseDuration(args[1])
		time.Sleep(d)
		printToken(args[2])
	case "hang":
		fmt.Fprintln(os.Stderr, "fake plugin: waiting forever")
		time.Sleep(time.Hour)
	case "fail":
		fmt.Fprintln(os.Stderr, "fake plugin: credentials expired, run login")
		os.Exit(3)
	}
}

func printToken(file string) {
	b, err := os.ReadFile(file)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	out := map[string]any{
		"apiVersion": "client.authentication.k8s.io/v1",
		"kind":       "ExecCredential",
		"status":     map[string]any{"token": strings.TrimSpace(string(b))},
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
}
