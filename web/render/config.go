package render

import (
	"sync/atomic"
	"time"
)

// Settings are the operator-level knobs of the render package. The package
// never reads the environment: the host program calls Configure once at
// startup, before the first render (pool limits are fixed on first use).
// Zero fields take the defaults noted below.
type Settings struct {
	Engine        string        // "" | chrome | light | lightpanda — default engine
	URL           string        // remote render service; bypasses local browsers
	CDPURL        string        // attach to an existing DevTools endpoint
	LightpandaURL string        // Lightpanda CDP server (default :9222, else spawn)
	ChromeBin     string        // Chrome executable to launch
	Browsers      int           // max live browsers (LRU), default 2
	Tabs          int           // max concurrent pages, default 8
	Sessions      int           // max named page sessions, default 8
	SessionTTL    time.Duration // idle page-session lifetime, default 10m
	Headful       bool          // launch a visible Chrome
}

const (
	defaultBrowsers   = 2
	defaultTabs       = 8
	defaultSessions   = 8
	defaultSessionTTL = 10 * time.Minute
)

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

// config is the resolved pool sizing derived from Settings.
type config struct {
	browsers   int
	tabs       int
	sessions   int
	sessionTTL time.Duration
	headless   bool
}

// resolve fills defaults, so a non-positive limit never disables a bound.
func (s Settings) resolve() config {
	return config{
		browsers:   positiveOr(s.Browsers, defaultBrowsers),
		tabs:       positiveOr(s.Tabs, defaultTabs),
		sessions:   positiveOr(s.Sessions, defaultSessions),
		sessionTTL: positiveDurOr(s.SessionTTL, defaultSessionTTL),
		headless:   !s.Headful,
	}
}

func positiveOr(n, def int) int {
	if n > 0 {
		return n
	}
	return def
}

func positiveDurOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
