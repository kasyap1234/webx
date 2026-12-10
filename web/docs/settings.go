package docs

import "sync/atomic"

// Settings are the operator-level knobs of the docs package. The package
// never reads the environment: the host program calls Configure once at
// startup. The zero value is valid.
type Settings struct {
	Dir      string // pack directory; "" → ~/.webx/docs
	PacksURL string // remote pack index base; "" → DefaultPacksURL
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
