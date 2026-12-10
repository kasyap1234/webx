package fetch

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kasyap1234/webx/web/netguard"
)

// ClientOptions selects the transport and per-client behaviour for page
// fetches. Transports themselves are pooled process-wide (see pool.go), so
// building a client per request is cheap and keeps connections warm.
type ClientOptions struct {
	// Browser puts a real Chrome TLS fingerprint on the wire (uTLS) — the
	// difference between a net/http ClientHello (blocked by Cloudflare/Akamai
	// on sight) and traffic that passes first-line bot checks. The uTLS path
	// dials direct and ignores Proxy (honest limitation: proxy users want the
	// http tier).
	Browser bool
	Session string        // persistent cookie jar name under ~/.webx/sessions/
	Timeout time.Duration // whole-request deadline; 0 = none
	Proxy   string        // HTTP(S)/SOCKS5 proxy; "" falls back to WEBX_PROXY
	SkipTLS bool          // skip certificate verification (dev/staging targets)
	// Policy, when set, vets every dial (DNS-rebinding safe) and every
	// redirect hop. nil = unguarded, the CLI default.
	Policy *netguard.Policy
}

// Client returns an http.Client for page fetches — see ClientOptions.Browser
// and Proxy for the semantics of the arguments.
func Client(browser bool, session string, timeout time.Duration, proxy string) *http.Client {
	return NewClient(ClientOptions{Browser: browser, Session: session, Timeout: timeout, Proxy: proxy})
}

// ClientTLS is Client with an optional skip-verify — Firecrawl's
// skipTlsVerification, for dev/staging targets with bad certs.
func ClientTLS(browser bool, session string, timeout time.Duration, proxy string, skipTLS bool) *http.Client {
	return NewClient(ClientOptions{Browser: browser, Session: session, Timeout: timeout, Proxy: proxy, SkipTLS: skipTLS})
}

// NewClient builds an http.Client over a pooled transport. An invalid
// session name yields a jar-less client; Fetch rejects it earlier with an
// explicit error.
func NewClient(o ClientOptions) *http.Client {
	c := &http.Client{
		Transport:     transportFor(o),
		Timeout:       o.Timeout,
		CheckRedirect: o.Policy.CheckRedirect,
	}
	if o.Session != "" {
		if jar, err := openSessionJar(o.Session); err == nil {
			c.Jar = jar
		}
	}
	return c
}

// effectiveProxy resolves the proxy for a request: explicit, else the
// operator's WEBX_PROXY.
func effectiveProxy(proxy string) string {
	if proxy != "" {
		return proxy
	}
	return os.Getenv("WEBX_PROXY")
}

// checkProxy refuses caller-supplied proxies that the operator has not
// allow-listed (WEBX_PROXY_ALLOW, comma list of host or host:port) when a
// policy is active — an arbitrary proxy is a way to route a request to any
// internal host the policy would otherwise forbid. The operator's own
// WEBX_PROXY is always trusted.
func checkProxy(p *netguard.Policy, proxy string) error {
	if p == nil || proxy == "" || proxy == os.Getenv("WEBX_PROXY") {
		return nil
	}
	pu, err := url.Parse(proxy)
	if err != nil || pu.Host == "" {
		return fmt.Errorf("%w: invalid proxy url", netguard.ErrBlocked)
	}
	switch pu.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("%w: proxy scheme %q", netguard.ErrBlocked, pu.Scheme)
	}
	allowed := netguard.SplitCSV(os.Getenv("WEBX_PROXY_ALLOW"))
	host := strings.ToLower(pu.Host)
	if !slices.Contains(allowed, host) && !slices.Contains(allowed, strings.ToLower(pu.Hostname())) {
		return fmt.Errorf("%w: proxy %s is not in WEBX_PROXY_ALLOW", netguard.ErrBlocked, pu.Host)
	}
	return nil
}

// newStdTransport builds the pooled net/http transport for the plain tier.
func newStdTransport(k transportKey) *http.Transport {
	dialer := k.policy.Dialer(dialTimeout)
	t := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdleConns,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		IdleConnTimeout:       idleConnTimeout,
		TLSHandshakeTimeout:   dialTimeout,
		ExpectContinueTimeout: time.Second,
	}
	if k.insecure {
		t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	if k.proxy != "" {
		if pu, err := url.Parse(k.proxy); err == nil {
			t.Proxy = http.ProxyURL(pu)
			// The proxy was vetted by checkProxy (or is operator-set); the
			// guard cannot judge the far side of a proxy hop, and would
			// wrongly refuse an allow-listed internal proxy itself.
			t.DialContext = (*netguard.Policy)(nil).Dialer(dialTimeout).DialContext
		}
	}
	return t
}
