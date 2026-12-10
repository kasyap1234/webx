// Package config is the one place webx reads its environment. Binaries call
// Load once at startup, fail fast on the aggregated validation error, and
// hand the typed result to the library packages (see internal/boot). The
// libraries under web/ never read the environment themselves, so embedding
// them cannot be silently re-configured by a stray WEBX_* variable.
//
// Every setting is declared once, in schema, which drives parsing,
// validation, the key Registry, the `webx config` listing and typo
// detection for unknown WEBX_* variables.
package config

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Config is the validated, typed view of every WEBX_* setting, grouped by
// area. The zero value is not meaningful: obtain one from Load.
type Config struct {
	File     string // WEBX_CONFIG: path of the optional config.toml
	Fetch    Fetch
	Render   Render
	Search   Search
	Index    Index
	LLM      LLM
	Server   Server
	Security Security
	Jobs     Jobs
	MCP      MCP
	Docs     Docs
	Eval     Eval
	Fulfill  Fulfill
	Dev      Dev
}

// Fetch configures the HTTP fetch and crawl tiers.
type Fetch struct {
	Proxy            string   // operator's default outbound proxy
	ProxyAllow       []string // proxies callers may request (host or host:port)
	BotKey           string   // Web Bot Auth: Ed25519 JWK file
	BotDirectory     string   // Web Bot Auth: key directory URL
	CrawlConcurrency int
}

// Render configures the headless-browser tier.
type Render struct {
	Engine        string // "", chrome, light, lightpanda
	URL           string // remote render service
	CDPURL        string // attach to an existing CDP endpoint
	LightpandaURL string
	ChromeBin     string
	Browsers      int
	Tabs          int
	Sessions      int
	SessionTTL    time.Duration
	Headful       bool
}

// Search configures providers and the fan-out deadlines.
type Search struct {
	SearxngURLs     []string
	BraveKey        string
	MojeekKey       string
	KagiToken       string
	GithubToken     string
	ProviderTimeout time.Duration
	Timeout         time.Duration
	WeightsFile     string
}

// Index configures the local page index and its embedder.
type Index struct {
	DB         string
	EmbedModel string
	EmbedBase  string
	EmbedKey   string
	EmbedMode  string // chunk | page
	ANNMin     int
}

// LLM configures the OpenAI-compatible chat backend.
type LLM struct {
	Base      string
	Model     string
	Key       string
	MaxTokens int
	Timeout   time.Duration
}

// Server configures the HTTP API server and the remote-API client.
type Server struct {
	APIKey         string
	APIURL         string
	TrustedProxies []string
	MetricsPublic  bool
	UpgradeURL     string
	WebhookSecret  string
	CORSOrigins    []string
	RateRPM        int
	MaxConcurrency int
	TenantIndexMax int
}

// Security configures the outbound-target policy and licensing.
type Security struct {
	BlockPrivate  bool
	AllowNAT64    bool
	AllowDomains  []string
	DenyDomains   []string
	License       string
	LicensePubKey string
}

// Jobs configures async job retention and the webxd daemon.
type Jobs struct {
	TTL     time.Duration
	Addr    string
	Store   string
	DSN     string
	Workers int
}

// MCP configures the Model Context Protocol server.
type MCP struct {
	Tools   string
	Origins []string
}

// Docs configures the offline documentation packs.
type Docs struct {
	Dir      string
	PacksURL string
}

// Eval holds third-party credentials for `webx eval --vs`.
type Eval struct {
	ExaKey        string
	TavilyKey     string
	FirecrawlKey  string
	FirecrawlBase string
}

// Fulfill configures the webxl license-fulfilment service.
type Fulfill struct {
	MaintainerKey string
	PolarSecret   string
	PolarTiers    string
	StripeSecret  string
	StripeTiers   string
	StripeAPIKey  string
	ResendKey     string
	From          string
	MailboxDir    string
	Addr          string
}

// Dev holds knobs read only by repository tooling (bench, integration tests).
type Dev struct {
	BenchBase string
	TestPGDSN string
}

// Key describes one registered environment variable.
type Key struct {
	Name    string
	Alias   string
	Area    string
	Desc    string
	Default string
	Secret  bool
}

// Load parses every registered variable from env once. Unset or empty
// variables take their documented default; a set variable that fails
// validation is reported, never silently replaced. All problems are returned
// together as one error (errors.Join) so an operator fixes them in one pass.
func Load(env func(string) string) (Config, error) {
	var c Config
	var errs []error
	for _, f := range c.schema() {
		raw, name := lookup(env, f)
		if raw == "" {
			raw = f.Default
		}
		if raw == "" {
			continue
		}
		if err := f.set(raw); err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", name, redact(f, raw), err))
		}
	}
	return c, errors.Join(errs...)
}

func lookup(env func(string) string, f field) (raw, name string) {
	if v := strings.TrimSpace(env(f.Key)); v != "" {
		return v, f.Key
	}
	if f.Alias != "" {
		if v := strings.TrimSpace(env(f.Alias)); v != "" {
			return v, f.Alias
		}
	}
	return "", f.Key
}

// redact keeps secrets out of validation messages.
func redact(f field, raw string) string {
	if f.Secret {
		return "(redacted value)"
	}
	return fmt.Sprintf("%q", raw)
}

// Registry lists every known key in schema order (grouped by area).
func Registry() []Key {
	var c Config
	fs := c.schema()
	keys := make([]Key, len(fs))
	for i, f := range fs {
		keys[i] = Key{Name: f.Key, Alias: f.Alias, Area: f.Area, Desc: f.Desc, Default: f.Default, Secret: f.Secret}
	}
	return keys
}

// Entry is one key's effective value, redacted when secret.
type Entry struct {
	Key
	Value string
	Set   bool // true when the value is non-empty
}

// Effective lists c's values in Registry order. Secrets are masked so the
// output is safe to paste into a bug report.
func (c *Config) Effective() []Entry {
	byName := map[string]field{}
	for _, f := range c.schema() {
		byName[f.Key] = f
	}
	reg := Registry()
	out := make([]Entry, len(reg))
	for i, k := range reg {
		v := byName[k.Name].show()
		e := Entry{Key: k, Set: v != ""}
		switch {
		case k.Secret && e.Set:
			e.Value = "********"
		default:
			e.Value = v
		}
		out[i] = e
	}
	return out
}

// Unknown returns WEBX_*/WEBXD_* names in names that no schema field claims —
// almost always typos (WEBX_LLM_BASEE) that would otherwise be ignored.
func Unknown(names []string) []string {
	known := map[string]bool{}
	var c Config
	for _, f := range c.schema() {
		known[f.Key], known[f.Alias] = true, true
	}
	var out []string
	for _, n := range names {
		if (strings.HasPrefix(n, "WEBX_") || strings.HasPrefix(n, "WEBXD_")) && !known[n] && !known[strings.TrimPrefix(n, "WEBX_")] {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}
