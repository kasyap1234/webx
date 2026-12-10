package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kasyap1234/webx/internal/mcp"
	"github.com/kasyap1234/webx/internal/serve"
	"github.com/kasyap1234/webx/web/fetch"
)

// runCLI executes the real entrypoint with isolated config and global state.
// Cobra keeps flag values between Execute calls, so reset what tests touch.
func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	t.Setenv("WEBX_CONFIG", filepath.Join(t.TempDir(), "none.toml"))
	t.Setenv("WEBX_API_URL", "")
	reset := func() {
		format, apiURL, eJSON = "text", "", false
		for _, name := range []string{"api", "format"} {
			rootCmd.PersistentFlags().Lookup(name).Changed = false
		}
	}
	reset()
	t.Cleanup(reset)
	var out, errb bytes.Buffer
	code = run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestExitCodeClassification(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		name string
	}{
		{usageErrf("bad"), exitUsage, "usage"},
		{&fetch.FetchError{Code: fetch.CodeBlockedByPolicy, Message: "m"}, exitBlocked, "blocked_by_policy"},
		{&fetch.FetchError{Code: fetch.CodePaymentRequired, Message: "m"}, exitPayment, "payment_required"},
		{&fetch.FetchError{Code: fetch.CodeRateLimited, Message: "m"}, exitPayment, "rate_limited"},
		{&fetch.FetchError{Code: fetch.CodeUpStream, Message: "m"}, exitNetwork, "upstream"},
		{&fetch.FetchError{Code: fetch.CodeHTTPStatus, Message: "m"}, exitNetwork, "http_status"},
		{&fetch.FetchError{Code: fetch.CodeInvalidURL, Message: "m"}, exitUsage, "invalid_url"},
		{fmt.Errorf("wrap: %w", context.Canceled), exitInterrupted, "interrupted"},
		{errors.New("403 Forbidden: nope"), exitBlocked, "forbidden"},
		{errors.New("402 Payment Required: pay"), exitPayment, "payment_required"},
		{errors.New("401 Unauthorized"), exitPayment, "unauthorized"},
		{errors.New("429 Too Many Requests"), exitPayment, "rate_limited"},
		{errors.New("502 Bad Gateway"), exitNetwork, "server_error"},
		{context.DeadlineExceeded, exitNetwork, "network"},
		{errors.New("something else"), exitGeneric, "error"},
	} {
		if code, name := classify(tc.err); code != tc.code || name != tc.name {
			t.Errorf("classify(%v) = %d,%s want %d,%s", tc.err, code, name, tc.code, tc.name)
		}
	}
}

func TestExitCodesEndToEnd(t *testing.T) {
	if code, _, _ := runCLI(t, "version"); code != exitOK {
		t.Errorf("version → %d", code)
	}
	if code, _, errs := runCLI(t, "--nope"); code != exitUsage || !strings.Contains(errs, "Error:") {
		t.Errorf("unknown flag → %d %q", code, errs)
	}
	if code, _, _ := runCLI(t, "frobnicate"); code != exitUsage {
		t.Errorf("unknown command → %d", code)
	}
	if code, _, _ := runCLI(t, "scrape"); code != exitUsage {
		t.Errorf("missing arg → %d", code)
	}
	if code, _, _ := runCLI(t, "-f", "xml", "version"); code != exitUsage {
		t.Errorf("bad --format → %d", code)
	}
	// refused connection: deterministic, offline, and a network failure
	if code, _, _ := runCLI(t, "--api", "http://127.0.0.1:1", "scrape", "https://example.com"); code != exitNetwork {
		t.Errorf("unreachable api → %d", code)
	}
}

func TestJSONErrorEnvelope(t *testing.T) {
	for _, args := range [][]string{
		{"-f", "json", "--api", "http://127.0.0.1:1", "scrape", "https://example.com"},
		{"search", "-f", "json", "--api", "http://127.0.0.1:1", "q"}, // search used to ignore the contract
		{"crawl", "--format=json", "--api", "http://127.0.0.1:1", "https://x", "goal"},
	} {
		code, stdout, stderr := runCLI(t, args...)
		var env errorEnvelope
		if err := json.Unmarshal([]byte(stderr), &env); err != nil {
			t.Fatalf("%v: stderr is not a JSON envelope: %q", args, stderr)
		}
		if env.Error == "" || env.Code != "network" || env.ExitCode != exitNetwork || code != exitNetwork {
			t.Errorf("%v: envelope %+v code %d", args, env, code)
		}
		if stdout != "" {
			t.Errorf("%v: payload stream must stay empty on failure, got %q", args, stdout)
		}
	}
	// usage errors honour json too, even though the flag parse failed
	code, _, stderr := runCLI(t, "-f", "json", "--bogus")
	var env errorEnvelope
	if json.Unmarshal([]byte(stderr), &env) != nil || env.Code != "usage" || code != exitUsage {
		t.Errorf("usage envelope: code %d stderr %q", code, stderr)
	}
	// text mode stays human
	if _, _, stderr := runCLI(t, "--bogus"); strings.HasPrefix(stderr, "{") {
		t.Errorf("text mode emitted JSON: %q", stderr)
	}
}

func TestPaymentEnvelopeCarriesMetadata(t *testing.T) {
	var buf bytes.Buffer
	err := &fetch.FetchError{Code: fetch.CodePaymentRequired, Message: "pay", Payment: &fetch.PaymentInfo{}}
	if code := writeError(&buf, true, err); code != exitPayment {
		t.Fatalf("code %d", code)
	}
	var m map[string]any
	if json.Unmarshal(buf.Bytes(), &m) != nil || m["payment"] == nil || m["exit_code"].(float64) != exitPayment {
		t.Fatalf("envelope = %s", buf.String())
	}
}

func TestFormatIsGlobalOnly(t *testing.T) {
	for _, c := range rootCmd.Commands() {
		if c.LocalNonPersistentFlags().Lookup("format") != nil {
			t.Errorf("%s still defines its own --format", c.Name())
		}
		if f := c.InheritedFlags().Lookup("format"); f == nil || f.Shorthand != "f" {
			t.Errorf("%s does not inherit global -f/--format", c.Name())
		}
	}
	for _, in := range []string{"", "text", "md", "markdown", "JSON"} {
		if _, err := normalizeFormat(in); err != nil {
			t.Errorf("normalizeFormat(%q): %v", in, err)
		}
	}
}

func TestEvalJSONAliasAndGlobalFormat(t *testing.T) {
	_, viaFlag, _ := runCLI(t, "eval", "--cite", "--json")
	_, viaFormat, _ := runCLI(t, "eval", "--cite", "-f", "json")
	for name, out := range map[string]string{"--json": viaFlag, "-f json": viaFormat} {
		if !strings.HasPrefix(strings.TrimSpace(out), "{") {
			t.Errorf("eval %s did not emit JSON: %.60q", name, out)
		}
	}
}

func TestAPIGuard(t *testing.T) {
	code, _, errs := runCLI(t, "--api", "http://127.0.0.1:1", "index", "https://example.com")
	if code != exitUsage || !strings.Contains(errs, "--api is not supported by `webx index`") {
		t.Errorf("unsupported --api → %d %q", code, errs)
	}
	// meta commands ignore --api
	if code, _, _ := runCLI(t, "--api", "http://127.0.0.1:1", "version"); code != exitOK {
		t.Errorf("version with --api → %d", code)
	}
	// env default only: warns, clears, never silently remote
	t.Setenv("WEBX_API_URL", "http://127.0.0.1:1")
	apiURL = ""
	rootCmd.PersistentFlags().Lookup("api").Changed = false
	var errb bytes.Buffer
	indexCmd.SetErr(&errb)
	if err := preRun(indexCmd, nil); err != nil {
		t.Fatalf("env default must not fail: %v", err)
	}
	if apiURL != "" || !strings.Contains(errb.String(), "WEBX_API_URL ignored") {
		t.Errorf("unsupported command must warn and not inherit WEBX_API_URL (api=%q, warn=%q)", apiURL, errb.String())
	}
	apiURL = ""
	if err := preRun(scrapeCmd, nil); err != nil || apiURL != "http://127.0.0.1:1" {
		t.Errorf("supported command must pick up WEBX_API_URL (err %v, api %q)", err, apiURL)
	}
	apiURL = ""
}

func TestVersionStamping(t *testing.T) {
	oldV, oldC, oldD := version, commit, date
	t.Cleanup(func() { version, commit, date = oldV, oldC, oldD })
	version, commit, date = "9.8.7", "abc1234", "2026-12-10"
	stampVersion()
	if rootCmd.Version != "9.8.7" || mcp.Version != "9.8.7" || serve.Version != "9.8.7" {
		t.Fatalf("cobra=%q mcp=%q serve=%q", rootCmd.Version, mcp.Version, serve.Version)
	}
	_, out, _ := runCLI(t, "version")
	for _, want := range []string{"9.8.7", "abc1234", "2026-12-10"} {
		if !strings.Contains(out, want) {
			t.Errorf("version output %q missing %q", out, want)
		}
	}
	_, out, _ = runCLI(t, "version", "-f", "json")
	var m map[string]string
	if json.Unmarshal([]byte(out), &m) != nil || m["version"] != "9.8.7" || m["commit"] != "abc1234" || m["date"] != "2026-12-10" {
		t.Errorf("version json = %q", out)
	}
	if _, out, _ = runCLI(t, "--version"); !strings.Contains(out, "9.8.7") {
		t.Errorf("--version = %q", out)
	}
	// unstamped builds must not report the old hard-coded 0.1.0
	version = "dev"
	stampVersion()
	if rootCmd.Version == "0.1.0" || rootCmd.Version == "" {
		t.Errorf("dev build version = %q", rootCmd.Version)
	}
}

func TestOnExitHookRuns(t *testing.T) {
	calls := 0
	old := onExit
	onExit = func() { calls++ }
	t.Cleanup(func() { onExit = old })
	runCLI(t, "version")
	runCLI(t, "--bogus")
	if calls != 2 {
		t.Fatalf("onExit ran %d times, want once per invocation", calls)
	}
}

// ── config file ──────────────────────────────────────────────────────────

func TestParseConfig(t *testing.T) {
	got, err := parseConfig(strings.NewReader(`
# comment
[ignored-section]
llm_base = "http://localhost:11434/v1"   # trailing
WEBX_PROXY = http://p:8080
index_db = "~/idx.db"
mcp_tools = 'all'
`))
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	for k, v := range map[string]string{
		"WEBX_LLM_BASE": "http://localhost:11434/v1", "WEBX_PROXY": "http://p:8080",
		"WEBX_INDEX_DB": filepath.Join(home, "idx.db"), "WEBX_MCP_TOOLS": "all",
	} {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if _, err := parseConfig(strings.NewReader("garbage line")); err == nil {
		t.Error("malformed line must be reported")
	}
}

func TestConfigEnvWinsOverFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("proxy = \"from-file\"\nsearxng_url = \"file-searx\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEBX_CONFIG", path)
	t.Setenv("WEBX_PROXY", "from-env")
	os.Unsetenv("WEBX_SEARXNG_URL")
	t.Cleanup(func() { os.Unsetenv("WEBX_SEARXNG_URL") })
	loadConfigEnv(&bytes.Buffer{})
	if os.Getenv("WEBX_PROXY") != "from-env" {
		t.Error("environment must win over the file")
	}
	if os.Getenv("WEBX_SEARXNG_URL") != "file-searx" {
		t.Error("file value must fill unset variables")
	}
}

func TestConfigOnlySetsWebxKeys(t *testing.T) {
	// keys are always namespaced: `path = x` becomes WEBX_PATH, never PATH
	got, _ := parseConfig(strings.NewReader("path = /evil"))
	if _, ok := got["PATH"]; ok || got["WEBX_PATH"] != "/evil" {
		t.Fatalf("got %v", got)
	}
}

func TestMissingConfigIsSilent(t *testing.T) {
	t.Setenv("WEBX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	var warn bytes.Buffer
	loadConfigEnv(&warn)
	if warn.Len() != 0 {
		t.Fatalf("absent config warned: %q", warn.String())
	}
}

func TestWriteDefaultConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.toml")
	if err := writeDefaultConfig(path, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "llm_base") {
		t.Fatal("default config missing documented keys")
	}
	if err := writeDefaultConfig(path, false); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second write must refuse to overwrite, got %v", err)
	}
	if err := writeDefaultConfig(path, true); err != nil {
		t.Fatalf("--force: %v", err)
	}
	// the template itself must parse cleanly (all keys commented out)
	if vals, err := parseConfig(strings.NewReader(defaultConfig)); err != nil || len(vals) != 0 {
		t.Fatalf("default template parse: %v %v", vals, err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("config may hold keys, mode = %v", st.Mode().Perm())
	}
}
