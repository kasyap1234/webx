package eval

import "sync/atomic"

// Settings carries the third-party credentials used by `eval --vs`. The
// package never reads the environment: the host program calls Configure
// once at startup. Engines whose key is empty are skipped.
type Settings struct {
	ExaKey        string
	TavilyKey     string
	FirecrawlKey  string
	FirecrawlBase string // "" → https://api.firecrawl.dev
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
