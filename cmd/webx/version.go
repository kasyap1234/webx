package main

import (
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/kasyap1234/webx/internal/mcp"
	"github.com/kasyap1234/webx/internal/serve"
	"github.com/spf13/cobra"
)

// Stamped at link time by goreleaser:
//
//	-X main.version={{.Version}} -X main.commit={{.Commit}} -X main.date={{.Date}}
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// stampVersion propagates the build version everywhere it is reported:
// `webx --version`, the MCP serverInfo, and the HTTP /version route. Binaries
// built with plain `go install` carry no -X flags, so fall back to the module
// version and VCS revision the Go toolchain embeds.
func stampVersion() {
	if bi, ok := debug.ReadBuildInfo(); ok {
		if version == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			version = bi.Main.Version
		}
		for _, s := range bi.Settings {
			switch {
			case s.Key == "vcs.revision" && commit == "none":
				commit = s.Value[:min(len(s.Value), 12)]
			case s.Key == "vcs.time" && date == "unknown":
				date = s.Value
			}
		}
	}
	rootCmd.Version = version
	mcp.Version = version
	serve.Version = version
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version, commit and build date",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		stampVersion()
		if format == "json" {
			return printJSON(cmd, map[string]string{
				"version": version, "commit": commit, "date": date,
				"go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
			})
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "webx %s (commit %s, built %s, %s %s/%s)\n",
			version, commit, date, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return err
	},
}
