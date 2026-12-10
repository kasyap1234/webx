package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kasyap1234/webx/web/render"
	"github.com/spf13/cobra"
)

// onExit runs once after the command finishes (success, failure or signal),
// before the process exits: it reaps pooled browsers so Ctrl-C never
// orphans Chrome or Lightpanda.
var onExit = func() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = render.Shutdown(ctx)
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// run executes the CLI and returns the process exit code. SIGINT/SIGTERM
// cancel the context every command receives, so in-flight fetches and
// crawls stop; a second signal kills the process outright.
func run(args []string, stdout, stderr io.Writer) int {
	if err := loadConfig(args, stderr); err != nil {
		return writeError(stderr, wantsJSON(args), err)
	}
	stampVersion()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { <-ctx.Done(); stop() }() // restore default handling: next ^C is fatal
	defer onExit()

	// Cobra only seeds a subcommand's context once; refresh it so run() is
	// re-entrant (tests invoke it repeatedly).
	for _, c := range rootCmd.Commands() {
		c.SetContext(ctx)
	}
	rootCmd.SetArgs(args)
	rootCmd.SetOut(stdout)
	rootCmd.SetErr(stderr)
	err := rootCmd.ExecuteContext(ctx)
	if err == nil {
		return exitOK
	}
	if strings.HasPrefix(err.Error(), "unknown command") {
		err = usageErr(err)
	}
	if ctx.Err() != nil && !isUsage(err) {
		err = &exitErr{code: exitInterrupted, name: "interrupted", wrapped: err}
	}
	return writeError(stderr, wantsJSON(args), err)
}

func isUsage(err error) bool { c, _ := classify(err); return c == exitUsage }

// apiCommands are the commands with a server route behind --api.
var apiCommands = []string{"scrape", "search", "crawl", "batch", "jobs", "cancel", "map"}

// localOnlyMeta commands never talk to a server, so --api is irrelevant (and
// silent) for them.
var localOnlyMeta = []string{"version", "init", "help", "completion", "skill", "mcp", "serve", "docs", "config"}

func apiCommandsHelp() string { return strings.Join(apiCommands, "/") }

// preRun validates the global flags before any command runs.
func preRun(cmd *cobra.Command, _ []string) error {
	f, err := normalizeFormat(format)
	if err != nil {
		return err
	}
	format = f

	explicit := cmd.Flags().Changed("api")
	if apiURL == "" {
		apiURL = cfg.Server.APIURL
	}
	name := cmd.Name()
	if apiURL == "" || slices.Contains(apiCommands, name) || slices.Contains(localOnlyMeta, name) {
		return nil
	}
	if explicit {
		return usageErrf("--api is not supported by `webx %s` (supported: %s)", name, apiCommandsHelp())
	}
	// Env default only: don't break local-state commands for people who
	// export WEBX_API_URL, but never run locally in silence.
	fmt.Fprintf(cmd.ErrOrStderr(), "webx: WEBX_API_URL ignored — `%s` runs locally\n", name)
	apiURL = ""
	return nil
}

// printJSON writes v to the command's stdout as indented JSON.
func printJSON(cmd *cobra.Command, v any) error {
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
