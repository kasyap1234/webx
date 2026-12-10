package render

import (
	"strconv"
	"time"
)

// Tunables, all env-driven so one binary fits a laptop CLI and a multi-tenant
// server alike.
const (
	envBrowsers   = "WEBX_RENDER_BROWSERS"    // max live browsers (LRU), default 2
	envTabs       = "WEBX_RENDER_TABS"        // max concurrent pages, default 8
	envSessions   = "WEBX_RENDER_SESSIONS"    // max named page sessions, default 8
	envSessionTTL = "WEBX_RENDER_SESSION_TTL" // idle page-session lifetime, default 10m
	envHeadful    = "WEBX_RENDER_HEADFUL"     // "1"/"true" launches a visible Chrome
)

type config struct {
	browsers   int
	tabs       int
	sessions   int
	sessionTTL time.Duration
	headless   bool
}

// configFromEnv resolves limits through get (os.Getenv in production) so the
// parsing is testable without mutating process state. Non-positive or
// malformed values fall back to the defaults rather than disabling a bound.
func configFromEnv(get func(string) string) config {
	ttl := 10 * time.Minute
	if d, err := time.ParseDuration(get(envSessionTTL)); err == nil && d > 0 {
		ttl = d
	}
	headful, _ := strconv.ParseBool(get(envHeadful))
	return config{
		browsers:   positiveInt(get(envBrowsers), 2),
		tabs:       positiveInt(get(envTabs), 8),
		sessions:   positiveInt(get(envSessions), 8),
		sessionTTL: ttl,
		headless:   !headful,
	}
}

func positiveInt(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return def
}
