package search

import (
	"strings"
	"sync/atomic"
	"time"
)

// Settings are the operator-level knobs of the search package. The package
// never reads the environment: the host program calls Configure once at
// startup. The zero value is valid (keyless providers only, default
// deadlines).
type Settings struct {
	SearxngURLs     []string // SearXNG instances, rotated on failure
	BraveKey        string
	MojeekKey       string
	KagiToken       string
	GithubToken     string
	ProviderTimeout time.Duration // per-provider deadline; 0 → default
	Timeout         time.Duration // overall fan-out deadline; 0 → default
}

var settings atomic.Pointer[Settings]

// Configure installs s process-wide and returns the previous settings so
// tests can restore them.
func Configure(s Settings) (prev Settings) {
	prev = current()
	settings.Store(&s)
	return prev
}

func current() Settings {
	if s := settings.Load(); s != nil {
		return *s
	}
	return Settings{}
}

func braveKey() string    { return current().BraveKey }
func mojeekKey() string   { return current().MojeekKey }
func kagiToken() string   { return current().KagiToken }
func githubToken() string { return current().GithubToken }

// searxngBases returns the configured instances, trailing slashes trimmed.
func searxngBases() []string {
	var out []string
	for _, b := range current().SearxngURLs {
		if b = strings.TrimRight(strings.TrimSpace(b), "/"); b != "" {
			out = append(out, b)
		}
	}
	return out
}
