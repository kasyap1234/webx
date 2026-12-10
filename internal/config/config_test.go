package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func envOf(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"Fetch.CrawlConcurrency", c.Fetch.CrawlConcurrency, 4},
		{"Render.Browsers", c.Render.Browsers, 2},
		{"Render.Tabs", c.Render.Tabs, 8},
		{"Render.Sessions", c.Render.Sessions, 8},
		{"Render.SessionTTL", c.Render.SessionTTL, 10 * time.Minute},
		{"Render.Headful", c.Render.Headful, false},
		{"Search.ProviderTimeout", c.Search.ProviderTimeout, 4 * time.Second},
		{"Search.Timeout", c.Search.Timeout, 10 * time.Second},
		{"Index.EmbedMode", c.Index.EmbedMode, "chunk"},
		{"Index.ANNMin", c.Index.ANNMin, 250_000},
		{"LLM.MaxTokens", c.LLM.MaxTokens, 4096},
		{"LLM.Timeout", c.LLM.Timeout, 120 * time.Second},
		{"LLM.Base stays unset", c.LLM.Base, ""},
		{"Server.RateRPM", c.Server.RateRPM, 240},
		{"Server.MaxConcurrency", c.Server.MaxConcurrency, 0},
		{"Server.TenantIndexMax", c.Server.TenantIndexMax, 64},
		{"Security.BlockPrivate", c.Security.BlockPrivate, true},
		{"Jobs.TTL", c.Jobs.TTL, 7 * 24 * time.Hour},
		{"Jobs.Addr", c.Jobs.Addr, ":8080"},
		{"Jobs.Store", c.Jobs.Store, "pg"},
		{"Jobs.Workers", c.Jobs.Workers, 4},
		{"Fulfill.Addr", c.Fulfill.Addr, ":8090"},
	}
	for _, ck := range checks {
		if !reflect.DeepEqual(ck.got, ck.want) {
			t.Errorf("%s = %v, want %v", ck.name, ck.got, ck.want)
		}
	}
}

func TestLoadParsesTypedValues(t *testing.T) {
	c, err := Load(envOf(map[string]string{
		"WEBX_PROXY":                   "socks5://127.0.0.1:1080",
		"WEBX_PROXY_ALLOW":             " Proxy.Corp:8080 , ,other.corp",
		"WEBX_CRAWL_CONCURRENCY":       "9",
		"WEBX_RENDER_SESSION_TTL":      "90s",
		"WEBX_RENDER_HEADFUL":          "yes",
		"WEBX_RENDER_ENGINE":           "light",
		"WEBX_SEARXNG_URL":             "http://a:8888, https://b.example/",
		"WEBX_SEARCH_PROVIDER_TIMEOUT": "2500ms",
		"WEBX_INDEX_EMBED":             "page",
		"WEBX_LLM_TIMEOUT":             "600",
		"WEBX_TRUSTED_PROXIES":         "10.0.0.0/8, 192.0.2.1, ::1",
		"WEBX_METRICS_PUBLIC":          "ON",
		"WEBX_BLOCK_PRIVATE":           "off",
		"WEBX_ALLOW_DOMAINS":           " A.com , ,b.org",
		"WEBX_JOB_TTL":                 "0",
		"WEBX_MAX_CONCURRENCY":         "0",
		"WEBX_BRAVE_API_KEY":           "wins",
		"BRAVE_API_KEY":                "loses",
		"GITHUB_TOKEN":                 "alias-only",
		"WEBXD_STORE":                  "sqlite",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Fetch.Proxy != "socks5://127.0.0.1:1080" || !reflect.DeepEqual(c.Fetch.ProxyAllow, []string{"proxy.corp:8080", "other.corp"}) {
		t.Errorf("fetch = %+v", c.Fetch)
	}
	if c.Fetch.CrawlConcurrency != 9 || c.Render.SessionTTL != 90*time.Second || !c.Render.Headful || c.Render.Engine != "light" {
		t.Errorf("scalars: %+v %+v", c.Fetch, c.Render)
	}
	if !reflect.DeepEqual(c.Search.SearxngURLs, []string{"http://a:8888", "https://b.example/"}) || c.Search.ProviderTimeout != 2500*time.Millisecond {
		t.Errorf("search = %+v", c.Search)
	}
	if c.Index.EmbedMode != "page" || c.LLM.Timeout != 600*time.Second {
		t.Errorf("index/llm = %+v %+v", c.Index, c.LLM)
	}
	if !reflect.DeepEqual(c.Server.TrustedProxies, []string{"10.0.0.0/8", "192.0.2.1", "::1"}) || !c.Server.MetricsPublic {
		t.Errorf("server = %+v", c.Server)
	}
	if c.Security.BlockPrivate || !reflect.DeepEqual(c.Security.AllowDomains, []string{"a.com", "b.org"}) {
		t.Errorf("security = %+v", c.Security)
	}
	if c.Jobs.TTL != 0 || c.Server.MaxConcurrency != 0 || c.Jobs.Store != "sqlite" {
		t.Errorf("jobs = %+v", c.Jobs)
	}
	if c.Search.BraveKey != "wins" || c.Search.GithubToken != "alias-only" {
		t.Errorf("alias precedence: %+v", c.Search)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		key, val, want string
	}{
		{"WEBX_CRAWL_CONCURRENCY", "0", "at least 1"},
		{"WEBX_CRAWL_CONCURRENCY", "-2", "at least 1"},
		{"WEBX_CRAWL_CONCURRENCY", "four", "not an integer"},
		{"WEBX_RENDER_TABS", "-1", "at least 1"},
		{"WEBX_RATE_RPM", "-5", "at least 0"},
		{"WEBX_MAX_CONCURRENCY", "-1", "at least 0"},
		{"WEBX_RENDER_SESSION_TTL", "ten minutes", "not a duration"},
		{"WEBX_RENDER_SESSION_TTL", "-1s", "negative"},
		{"WEBX_SEARCH_TIMEOUT", "5", "not a duration"}, // no unit
		{"WEBX_LLM_TIMEOUT", "-3", "negative"},
		{"WEBX_LLM_TIMEOUT", "soon", "not a duration"},
		{"WEBX_JOB_TTL", "a week", "not a duration"},
		{"WEBX_BLOCK_PRIVATE", "maybe", "not a boolean"},
		{"WEBX_METRICS_PUBLIC", "2", "not a boolean"},
		{"WEBX_RENDER_HEADFUL", "sure", "not a boolean"},
		{"WEBX_RENDER_ENGINE", "firefox", "unknown value"},
		{"WEBX_INDEX_EMBED", "document", "unknown value"},
		{"WEBXD_STORE", "mysql", "unknown value"},
		{"WEBX_LLM_BASE", "localhost:11434", "valid URL"},
		{"WEBX_LLM_BASE", "ftp://host/", "scheme"},
		{"WEBX_PROXY", "not a url", "valid URL"},
		{"WEBX_PROXY", "ftp://p:1", "scheme"},
		{"WEBX_SEARXNG_URL", "http://ok:1,nope", "valid URL"},
		{"WEBX_CDP_URL", "tcp://x:1", "scheme"},
		{"WEBX_API_URL", "//host", "scheme"},
		{"WEBX_TRUSTED_PROXIES", "10.0.0.0/33", "IP address or CIDR"},
		{"WEBX_TRUSTED_PROXIES", "10.0.0.1, proxy.example", "IP address or CIDR"},
		{"WEBX_PROXY_ALLOW", "http://proxy:1", "host or host:port"},
		{"WEBX_ALLOW_DOMAINS", "https://a.com", "bare domain"},
		{"WEBX_DENY_DOMAINS", "a.com/path", "bare domain"},
		{"WEBX_LICENSE_PUBKEY", "not-base64!", "Ed25519"},
		{"WEBX_LICENSE_PUBKEY", "YWJj", "Ed25519"}, // valid base64, wrong length
		{"POLAR_TIERS", "prod_1", "id:tier"},
		{"STRIPE_TIERS", "price_1:pro:soon", "days"},
		{"STRIPE_TIERS", "price_1:pro:-4", "days"},
	}
	for _, c := range cases {
		_, err := Load(envOf(map[string]string{c.key: c.val}))
		if err == nil || !strings.Contains(err.Error(), c.key) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s=%q: err = %v, want it to mention the key and %q", c.key, c.val, err, c.want)
		}
	}
}

func TestLoadAggregatesAllErrors(t *testing.T) {
	_, err := Load(envOf(map[string]string{
		"WEBX_BLOCK_PRIVATE": "maybe", "WEBX_RATE_RPM": "-1", "WEBX_LLM_BASE": "nope",
	}))
	if err == nil {
		t.Fatal("expected an error")
	}
	var j interface{ Unwrap() []error }
	if !errors.As(err, &j) || len(j.Unwrap()) != 3 {
		t.Fatalf("want 3 joined errors, got %v", err)
	}
}

func TestErrorsNeverEchoSecretValues(t *testing.T) {
	if got := redact(field{Secret: true}, "topsecret"); strings.Contains(got, "topsecret") {
		t.Fatalf("secret echoed: %s", got)
	}
	if got := redact(field{}, "plain"); !strings.Contains(got, "plain") {
		t.Fatalf("non-secret value should be shown to help debugging: %s", got)
	}
}

func TestBlankValuesTakeDefaults(t *testing.T) {
	c, err := Load(envOf(map[string]string{"WEBX_RATE_RPM": "  ", "WEBX_LLM_BASE": ""}))
	if err != nil || c.Server.RateRPM != 240 || c.LLM.Base != "" {
		t.Fatalf("blank must equal unset: %v %+v", err, c.Server)
	}
}

func TestLayerEnvBeatsFile(t *testing.T) {
	env := Layer(envOf(map[string]string{"WEBX_PROXY": "http://env:1"}),
		map[string]string{"WEBX_PROXY": "http://file:1", "WEBX_LLM_MODEL": "from-file"})
	c, err := Load(env)
	if err != nil {
		t.Fatal(err)
	}
	if c.Fetch.Proxy != "http://env:1" || c.LLM.Model != "from-file" {
		t.Fatalf("layering: %+v %+v", c.Fetch, c.LLM)
	}
}

func TestUnknown(t *testing.T) {
	got := Unknown([]string{"PATH", "WEBX_LLM_BASE", "WEBX_LLM_BASEE", "WEBXD_WORKRES", "BRAVE_API_KEY", "HOME"})
	want := []string{"WEBXD_WORKRES", "WEBX_LLM_BASEE"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Unknown = %v, want %v", got, want)
	}
}

func TestEffectiveMasksSecrets(t *testing.T) {
	c, err := Load(envOf(map[string]string{"WEBX_LLM_KEY": "sk-topsecret", "WEBX_LLM_MODEL": "m", "WEBXD_DSN": "postgres://u:pw@h/db"}))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]Entry{}
	for _, e := range c.Effective() {
		seen[e.Name] = e
		if strings.Contains(e.Value, "topsecret") || strings.Contains(e.Value, "pw@") {
			t.Fatalf("%s leaked: %q", e.Name, e.Value)
		}
	}
	if seen["WEBX_LLM_KEY"].Value != "********" || !seen["WEBX_LLM_KEY"].Set {
		t.Errorf("LLM key = %+v", seen["WEBX_LLM_KEY"])
	}
	if seen["WEBXD_DSN"].Value != "********" {
		t.Errorf("DSN = %+v", seen["WEBXD_DSN"])
	}
	if seen["WEBX_LLM_MODEL"].Value != "m" || seen["WEBX_LLM_BASE"].Set {
		t.Errorf("plain values: %+v %+v", seen["WEBX_LLM_MODEL"], seen["WEBX_LLM_BASE"])
	}
	if seen["WEBX_RATE_RPM"].Value != "240" {
		t.Errorf("effective default missing: %+v", seen["WEBX_RATE_RPM"])
	}
}

func TestRegistryIsConsistent(t *testing.T) {
	reg := Registry()
	if len(reg) < 60 {
		t.Fatalf("registry suspiciously small: %d keys", len(reg))
	}
	seen := map[string]bool{}
	for _, k := range reg {
		for _, name := range []string{k.Name, k.Alias} {
			if name == "" {
				continue
			}
			if seen[name] {
				t.Errorf("%s registered twice", name)
			}
			seen[name] = true
		}
		if k.Desc == "" || k.Area == "" {
			t.Errorf("%s: missing description/area", k.Name)
		}
		secretName := strings.HasSuffix(k.Name, "_KEY") || strings.HasSuffix(k.Name, "_TOKEN") ||
			strings.HasSuffix(k.Name, "_SECRET") || strings.HasSuffix(k.Name, "_DSN") || strings.HasSuffix(k.Name, "_API_KEY")
		if secretName && !k.Secret {
			t.Errorf("%s looks secret but is not marked Secret", k.Name)
		}
	}
	// every default must itself pass the field's validation
	var c Config
	for _, f := range c.schema() {
		if f.Default == "" {
			continue
		}
		if err := f.set(f.Default); err != nil {
			t.Errorf("%s: default %q invalid: %v", f.Key, f.Default, err)
		}
	}
}

func TestParseFile(t *testing.T) {
	got, err := ParseFile(strings.NewReader(`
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
	if got["WEBX_LLM_BASE"] != "http://localhost:11434/v1" || got["WEBX_PROXY"] != "http://p:8080" || got["WEBX_MCP_TOOLS"] != "all" {
		t.Errorf("parsed = %v", got)
	}
	if v := got["WEBX_INDEX_DB"]; strings.HasPrefix(v, "~") || !strings.HasSuffix(v, "idx.db") {
		t.Errorf("~ not expanded: %q", v)
	}
	if _, err := ParseFile(strings.NewReader("garbage line")); err == nil {
		t.Error("malformed line must be reported")
	}
	// keys are always namespaced: `path = x` becomes WEBX_PATH, never PATH
	got, _ = ParseFile(strings.NewReader("path = /evil"))
	if _, ok := got["PATH"]; ok || got["WEBX_PATH"] != "/evil" {
		t.Errorf("namespacing: %v", got)
	}
}

func TestReadFileMissingIsNotAnError(t *testing.T) {
	if m, err := ReadFile(t.TempDir() + "/absent.toml"); err != nil || m != nil {
		t.Fatalf("absent file: %v %v", m, err)
	}
	if m, err := ReadFile(""); err != nil || m != nil {
		t.Fatalf("empty path: %v %v", m, err)
	}
}

func TestFilePath(t *testing.T) {
	if got := FilePath(envOf(map[string]string{"WEBX_CONFIG": "/x/y.toml"})); got != "/x/y.toml" {
		t.Fatalf("WEBX_CONFIG ignored: %q", got)
	}
	if got := FilePath(envOf(nil)); !strings.HasSuffix(got, "/.webx/config.toml") {
		t.Fatalf("default path = %q", got)
	}
}
