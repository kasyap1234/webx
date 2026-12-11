package fetch

// pool.go — process-wide transport cache. Building an http.Transport per
// fetch threw away every keep-alive connection (and, on the uTLS path, a
// full Chrome handshake each time). Transports are now long-lived and
// shared, keyed by everything that changes how a connection is made.

import (
	"net/http"
	"time"

	"github.com/kasyap1234/webx/web/netguard"
)

const (
	maxPooledTransports = 64
	maxIdleConns        = 128
	maxIdleConnsPerHost = 8
	idleConnTimeout     = 90 * time.Second
	dialTimeout         = 10 * time.Second
)

// transportKey identifies one pooled transport. policy is part of the key
// because it changes the dialer: a guarded and an unguarded fetch must
// never share connections.
type transportKey struct {
	chrome   bool // uTLS Chrome fingerprint vs. stock net/http
	proxy    string
	insecure bool
	policy   *netguard.Policy
}

// transports is a bounded LRU; evicting a transport closes its idle
// connections so sockets are not stranded behind a dropped reference.
var transports = newLRU(maxPooledTransports, func(_ transportKey, rt http.RoundTripper) {
	if c, ok := rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
})

func keyFor(o ClientOptions) transportKey {
	k := transportKey{chrome: o.Browser, insecure: o.SkipTLS, policy: o.Policy}
	if !o.Browser { // the uTLS tier ignores proxies — don't fragment its pool
		k.proxy = effectiveProxy(o.Proxy)
	}
	return k
}

func transportFor(o ClientOptions) http.RoundTripper {
	k := keyFor(o)
	return transports.GetOrAdd(k, func() http.RoundTripper {
		if k.chrome {
			return newChromeTransport(k)
		}
		return newStdTransport(k)
	})
}
