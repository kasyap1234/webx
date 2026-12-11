package fetch

// chrometls.go — the Chrome-fingerprint (uTLS) transport, pooled.
//
// Anti-bot layers hash the TLS ClientHello (JA3/JA4), so the browser tier
// handshakes with uTLS's Chrome profile. Connections are then pooled by
// the stock HTTP stacks: x/net/http2 for h2 (one multiplexed conn per
// host) and net/http for http/1.1 keep-alive. The handshake happens inside
// their DialTLSContext hooks, so each host pays it once, not per request.
//
// A Chrome hello offers both h2 and http/1.1; if the server picks
// http/1.1, the conn cannot be handed to the h2 transport. The h2 dial hook
// then parks the conn, remembers the host as h1-only, and fails with
// errUseHTTP1 so RoundTrip replays the request on the h1 transport, whose
// dial hook adopts the parked conn — no second handshake.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
	"golang.org/x/net/idna"
)

const (
	h1Only          = "http/1.1"
	maxParkedPerKey = 4
	maxHostProtos   = 1024
	// parkedTTL bounds how long a handshaken conn may wait for adoption: the
	// h1 fallback dials immediately, so anything older is an orphan (the
	// request was cancelled in between) and holds a socket for nothing.
	parkedTTL = 10 * time.Second
)

var errUseHTTP1 = errors.New("chrometls: server negotiated http/1.1")

type chromeTransport struct {
	dialer   *net.Dialer
	insecure bool

	h2    *http2.Transport // https, ALPN h2
	h1    *http.Transport  // https, ALPN http/1.1
	plain *http.Transport  // http:// — no TLS, nothing to fingerprint

	protos *lruCache[string, string] // host:port → negotiated protocol

	mu     sync.Mutex
	parked map[string][]parkedConn // handshaken h1 conns awaiting adoption
}

type parkedConn struct {
	conn net.Conn
	at   time.Time
}

func newChromeTransport(k transportKey) *chromeTransport {
	t := &chromeTransport{
		dialer:   k.policy.Dialer(dialTimeout),
		insecure: k.insecure,
		protos:   newLRU[string, string](maxHostProtos, nil),
		parked:   map[string][]parkedConn{},
	}
	t.h2 = &http2.Transport{
		DialTLSContext:  t.dialH2,
		IdleConnTimeout: idleConnTimeout,
		ReadIdleTimeout: 30 * time.Second, // PING idle conns so dead ones are dropped
	}
	t.h1 = &http.Transport{
		DialTLSContext:      t.dialH1,
		MaxIdleConns:        maxIdleConns,
		MaxIdleConnsPerHost: maxIdleConnsPerHost,
		IdleConnTimeout:     idleConnTimeout,
	}
	t.plain = newStdTransport(transportKey{policy: k.policy})
	return t
}

// RoundTrip routes https through the pooled uTLS stacks and http through
// the plain transport.
func (t *chromeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return t.plain.RoundTrip(req)
	}
	if proto, _ := t.protos.Get(canonicalAddr(req.URL)); proto == h1Only {
		return t.h1.RoundTrip(req)
	}
	resp, err := t.h2.RoundTrip(req)
	if errors.Is(err, errUseHTTP1) {
		return t.h1.RoundTrip(req)
	}
	return resp, err
}

// CloseIdleConnections releases pooled sockets — called on LRU eviction.
func (t *chromeTransport) CloseIdleConnections() {
	t.h2.CloseIdleConnections()
	t.h1.CloseIdleConnections()
	t.plain.CloseIdleConnections()
	t.mu.Lock()
	defer t.mu.Unlock()
	for addr, conns := range t.parked {
		for _, pc := range conns {
			pc.conn.Close()
		}
		delete(t.parked, addr)
	}
}

func (t *chromeTransport) dialH2(ctx context.Context, _, addr string, _ *tls.Config) (net.Conn, error) {
	conn, err := t.handshake(ctx, addr, []string{"h2", h1Only})
	if err != nil {
		return nil, err
	}
	if conn.ConnectionState().NegotiatedProtocol == "h2" {
		return conn, nil
	}
	t.protos.Add(addr, h1Only, 0)
	t.park(addr, conn)
	return nil, errUseHTTP1
}

func (t *chromeTransport) dialH1(ctx context.Context, _, addr string) (net.Conn, error) {
	if c := t.takeParked(addr); c != nil {
		return c, nil
	}
	return t.handshake(ctx, addr, []string{h1Only})
}

func (t *chromeTransport) park(addr string, c net.Conn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	live := t.parked[addr][:0]
	for _, pc := range t.parked[addr] {
		if now.Sub(pc.at) > parkedTTL {
			pc.conn.Close()
			continue
		}
		live = append(live, pc)
	}
	t.parked[addr] = live
	if len(live) >= maxParkedPerKey {
		c.Close()
		return
	}
	t.parked[addr] = append(t.parked[addr], parkedConn{conn: c, at: now})
}

func (t *chromeTransport) takeParked(addr string) net.Conn {
	t.mu.Lock()
	defer t.mu.Unlock()
	conns := t.parked[addr]
	for len(conns) > 0 {
		pc := conns[len(conns)-1]
		conns = conns[:len(conns)-1]
		t.parked[addr] = conns
		if time.Since(pc.at) > parkedTTL {
			pc.conn.Close()
			continue
		}
		return pc.conn
	}
	return nil
}

// handshake dials addr (through the policy-aware dialer) and completes a
// Chrome-impersonating TLS handshake offering the given ALPN protocols.
func (t *chromeTransport) handshake(ctx context.Context, addr string, alpn []string) (*utls.UConn, error) {
	conn, err := t.dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	host, _, _ := net.SplitHostPort(addr)
	uconn := utls.UClient(conn, &utls.Config{ServerName: host, InsecureSkipVerify: t.insecure}, utls.HelloChrome_Auto)
	// JA3/JA4 hash extension types and order, not the ALPN list contents,
	// so rewriting the list keeps the fingerprint while choosing the protocol.
	if err := uconn.BuildHandshakeState(); err != nil {
		conn.Close()
		return nil, err
	}
	for _, e := range uconn.Extensions {
		if a, ok := e.(*utls.ALPNExtension); ok {
			a.AlpnProtocols = alpn
		}
	}
	hctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	if err := uconn.HandshakeContext(hctx); err != nil {
		conn.Close()
		return nil, fmt.Errorf("utls handshake %s: %w", host, err)
	}
	return uconn, nil
}

// canonicalAddr is host:port with the scheme's default port filled in, the
// form the dial hooks receive.
// The host is IDNA-converted because net/http hands the hooks the punycode
// form: a Unicode key here would never match what dialH2 recorded.
func canonicalAddr(u *url.URL) string {
	host := u.Hostname()
	if a, err := idna.Lookup.ToASCII(host); err == nil {
		host = a
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(host, port)
}
