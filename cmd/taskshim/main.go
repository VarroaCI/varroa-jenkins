// Command taskshim is the program that Varroa mounts into the sandbox of an agent
// task as /varroa/bin/varroa-task-shim. It starts the command after "--" and
// reports the run. The rules are in internal/agenttask/shim.
//
// It imports only the standard library and that package, because its image holds
// one static binary.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/shim"
)

// version is set by the build.
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("varroa-task-shim", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, "usage: varroa-task-shim -- COMMAND [ARG...]") } //nolint:errcheck // No other place can show the error.
	showVersion := flags.Bool("version", false, "print the version")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return shim.ExitNotStarted
	}
	if *showVersion {
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}
	cfg, err := shim.ConfigFromEnv(getenv)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "varroa-task-shim:", err)
		return shim.ExitNotStarted
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return shim.Run(ctx, cfg, flags.Args())
}
