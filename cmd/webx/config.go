package main

// config.go — `webx config`, `webx init` and the startup config load.
//
// The file format and validation live in internal/config; this file wires
// them into the CLI. ~/.webx/config.toml is layered under the environment
// (env wins).

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/kasyap1234/webx/internal/boot"
	"github.com/kasyap1234/webx/internal/config"
	"github.com/spf13/cobra"
)

const defaultConfig = `# webx configuration — loaded at startup into WEBX_* environment variables.
# Environment variables already set in your shell take precedence over this file.
# Keys may omit the WEBX_ prefix. Uncomment what you need.

# Search providers
# searxng_url = "http://localhost:8888"   # SearXNG instance(s), comma-separated
# brave_api_key = ""
# github_token = ""                       # raises GitHub code-search rate limits

# LLM backend for extract / research / verify / answer (OpenAI-compatible)
# llm_base = "http://localhost:11434/v1"
# llm_model = "llama3.1"
# llm_key = ""

# Semantic search / crawling
# embed_model = ""
# embed_base = ""

# Fetching
# proxy = ""
# render_engine = "chrome"                # chrome | light
# index_db = "~/.webx/index.db"

# Remote server: run scrape/search/crawl/batch/jobs/map on a webx server
# api_url = "https://webx.example.com"
# api_key = ""

# MCP server (webx mcp)
# mcp_tools = "default"                   # default | all | comma list, e.g. "search,read,batch"
# mcp_origins = ""                        # extra browser origins allowed on /mcp (loopback always is)
`

// cfg is the validated configuration of this invocation, set once by run().
var cfg config.Config

// loadConfig layers the config file under the environment, validates every
// setting, warns about unknown WEBX_* keys and installs the result into the
// library packages. A broken file is only warned about (it must not brick
// the CLI); an invalid value is an error — unless the command is one that
// must keep working to repair the setup (init, config, version, help).
func loadConfig(args []string, stderr io.Writer) error {
	path := config.FilePath(config.OSEnv)
	file, err := config.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "webx: config %s: %v\n", path, err)
	}
	c, err := config.Load(config.Layer(config.OSEnv, file))
	names := config.EnvNames()
	for k := range file {
		names = append(names, k)
	}
	for _, w := range boot.Warnings(names) {
		fmt.Fprintf(stderr, "webx: %s\n", w)
	}
	cfg = c
	if err != nil {
		if repairCommand(args) {
			fmt.Fprintf(stderr, "webx: invalid configuration:\n%v\n", err)
			return nil
		}
		return usageErrf("invalid configuration:\n%v", err)
	}
	if err := boot.Apply(c); err != nil {
		return usageErr(err)
	}
	return nil
}

// repairCommand reports whether args name a command that must run even with
// an invalid configuration.
func repairCommand(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			// The root's value-taking flags consume the next word
			// ("-f json config": json is a value, not the command).
			if !strings.Contains(a, "=") && slices.Contains([]string{"-f", "--format", "--api"}, a) {
				i++
			}
			continue
		}
		return slices.Contains([]string{"init", "config", "version", "help", "completion"}, a)
	}
	return false
}

var configCmd = &cobra.Command{
	Use:   "config",
	Short: "Show every WEBX_* setting with its effective value",
	Long: `config lists every recognised setting — its effective value after layering
the environment over ~/.webx/config.toml, and its default. Secret values
(*_KEY, *_TOKEN, *_SECRET) are masked. Use -f json for machine output.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		entries := cfg.Effective()
		if format == "json" {
			return printJSON(cmd, entries)
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "KEY\tVALUE\tDEFAULT")
		for _, e := range entries {
			fmt.Fprintf(w, "%s\t%s\t%s\n", e.Name, e.Value, e.Default)
		}
		return w.Flush()
	},
}

var initForce bool

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Write a commented default ~/.webx/config.toml, then run doctor",
	Long: `init is non-interactive: it writes a commented default config (never
overwriting an existing one unless --force) and then probes your search
providers, so a fresh install ends with a verified setup.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path := config.FilePath(config.OSEnv)
		if path == "" {
			return fmt.Errorf("cannot locate a home directory; set WEBX_CONFIG")
		}
		switch err := writeDefaultConfig(path, initForce); {
		case errors.Is(err, fs.ErrExist):
			fmt.Fprintf(cmd.ErrOrStderr(), "webx: %s exists — keeping it (use --force to overwrite)\n", path)
		case err != nil:
			return err
		default:
			fmt.Fprintf(cmd.ErrOrStderr(), "webx: wrote %s\n", path)
		}
		return doctorCmd.RunE(cmd, nil)
	},
}

func init() {
	initCmd.Flags().BoolVar(&initForce, "force", false, "overwrite an existing config file")
}

// writeDefaultConfig creates path (and its directory) with the default
// template. Without force it returns fs.ErrExist rather than clobbering.
func writeDefaultConfig(path string, force bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o600) // may hold API keys
	if err != nil {
		return err
	}
	if _, err := io.WriteString(f, defaultConfig); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
