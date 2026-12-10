package main

// config.go — ~/.webx/config.toml: durable defaults for WEBX_* settings.
//
// The file is a flat key = value list (a TOML subset, so no new dependency).
// Keys are WEBX_* environment names, case-insensitive, with the WEBX_ prefix
// optional (`llm_base` == `WEBX_LLM_BASE`). It is loaded once at startup into
// the process environment; a variable that is already set always wins, so
// `WEBX_X=1 webx ...` overrides the file.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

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

// configPath is $WEBX_CONFIG or ~/.webx/config.toml.
func configPath() string {
	if p := os.Getenv("WEBX_CONFIG"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".webx", "config.toml")
}

// loadConfigEnv applies the config file to the environment (env wins).
// Problems are reported as warnings: a broken config must not brick the CLI.
func loadConfigEnv(warn io.Writer) {
	path := configPath()
	if path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(warn, "webx: config %s: %v\n", path, err)
		}
		return
	}
	defer f.Close()
	vals, err := parseConfig(f)
	if err != nil {
		fmt.Fprintf(warn, "webx: config %s: %v\n", path, err)
	}
	for k, v := range vals {
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
}

// parseConfig reads flat `key = value` lines. Blank lines, # comments and
// [section] headers are skipped; values may be "quoted" or bare. Returned
// keys are normalised to WEBX_*; a leading ~/ in values expands to $HOME.
func parseConfig(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == '[' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return out, fmt.Errorf("line %d: expected key = value", n)
		}
		key := strings.ToUpper(strings.TrimSpace(k))
		if !strings.HasPrefix(key, "WEBX_") {
			key = "WEBX_" + key
		}
		out[key] = expandHome(unquote(stripComment(strings.TrimSpace(v))))
	}
	return out, sc.Err()
}

// stripComment drops a trailing `# comment` that follows the value
// (outside quotes).
func stripComment(v string) string {
	if strings.HasPrefix(v, `"`) {
		if end := strings.Index(v[1:], `"`); end >= 0 {
			return v[:end+2]
		}
		return v
	}
	if i := strings.Index(v, " #"); i >= 0 {
		return strings.TrimSpace(v[:i])
	}
	return v
}

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return v[1 : len(v)-1]
	}
	return v
}

func expandHome(v string) string {
	if rest, ok := strings.CutPrefix(v, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return v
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
		path := configPath()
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
