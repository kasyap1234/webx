package fetch

import (
	"context"
	"crypto/tls"
	"errors"
	"github.com/kasyap1234/webx/internal/testconf"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasyap1234/webx/web/netguard"
)

// countConns wires a connection counter into srv before it starts.
func countConns(srv *httptest.Server) *atomic.Int64 {
	var n atomic.Int64
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			n.Add(1)
		}
	}
	return &n
}

func getBody(t *testing.T, c *http.Client, url string) *http.Response {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func TestTransportsArePooledByKey(t *testing.T) {
	a := NewClient(ClientOptions{})
	b := NewClient(ClientOptions{Timeout: time.Second}) // timeout is per-client, not per-transport
	if a.Transport != b.Transport {
		t.Fatal("identical transport options must share one pooled transport")
	}
	for name, o := range map[string]ClientOptions{
		"insecure": {SkipTLS: true},
		"chrome":   {Browser: true},
		"proxy":    {Proxy: "http://proxy.example:8080"},
		"policy":   {Policy: &netguard.Policy{BlockPrivate: true}},
	} {
		if NewClient(o).Transport == a.Transport {
			t.Errorf("%s must not share the default transport", name)
		}
	}
}

func TestPooledTransportReusesConnections(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	conns := countConns(srv)
	srv.Start()
	defer srv.Close()
	for range 8 {
		getBody(t, NewClient(ClientOptions{}), srv.URL)
	}
	if got := conns.Load(); got != 1 {
		t.Fatalf("8 sequential fetches opened %d connections, want 1", got)
	}
}

func TestChromeTransportPoolsHTTP2(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.EnableHTTP2 = true
	conns := countConns(srv)
	srv.StartTLS()
	defer srv.Close()

	c := NewClient(ClientOptions{Browser: true, SkipTLS: true})
	for range 6 {
		if resp := getBody(t, c, srv.URL); resp.ProtoMajor != 2 {
			t.Fatalf("proto = %s, want h2", resp.Proto)
		}
	}
	if got := conns.Load(); got != 1 {
		t.Fatalf("uTLS h2 opened %d connections for 6 requests, want 1 (multiplexed)", got)
	}
}

// An http/1.1-only server negotiates http/1.1 over uTLS: the first
// handshaken conn must be adopted by the h1 transport (no second
// handshake) and then kept alive.
func TestChromeTransportFallsBackToHTTP1(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = &tls.Config{NextProtos: []string{"http/1.1"}}
	conns := countConns(srv)
	srv.StartTLS()
	defer srv.Close()

	c := NewClient(ClientOptions{Browser: true, SkipTLS: true})
	for range 6 {
		if resp := getBody(t, c, srv.URL); resp.ProtoMajor != 1 {
			t.Fatalf("proto = %s, want http/1.1", resp.Proto)
		}
	}
	if got := conns.Load(); got != 1 {
		t.Fatalf("h1 fallback opened %d connections for 6 requests, want 1", got)
	}
}

func TestChromeTransportPlainHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	// http:// used to be sent a TLS ClientHello; it must go out as plain HTTP.
	getBody(t, NewClient(ClientOptions{Browser: true}), srv.URL)
}

func TestPoolEvictionClosesIdleConnections(t *testing.T) {
	var closed []transportKey
	c := newLRU(2, func(k transportKey, _ http.RoundTripper) { closed = append(closed, k) })
	for _, host := range []string{"a", "b", "c"} {
		k := transportKey{proxy: host}
		c.GetOrAdd(k, func() http.RoundTripper { return http.DefaultTransport })
	}
	if len(closed) != 1 || closed[0].proxy != "a" {
		t.Fatalf("evicted = %+v, want only the least-recently-used key", closed)
	}
}

func TestGuardedClientRefusesPrivateDial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("internal"))
	}))
	defer srv.Close()
	c := NewClient(ClientOptions{Policy: &netguard.Policy{BlockPrivate: true}})
	if resp, err := c.Get(srv.URL); err == nil {
		resp.Body.Close()
		t.Fatal("guarded client dialled a loopback address")
	} else if !errors.Is(err, netguard.ErrBlocked) {
		t.Fatalf("err = %v, want ErrBlocked", err)
	}
	cc := NewClient(ClientOptions{Browser: true, SkipTLS: true, Policy: &netguard.Policy{BlockPrivate: true}})
	if resp, err := cc.Get("https://" + srv.Listener.Addr().String()); err == nil {
		resp.Body.Close()
		t.Fatal("guarded uTLS client dialled a loopback address")
	} else if !errors.Is(err, netguard.ErrBlocked) {
		t.Fatalf("uTLS err = %v, want ErrBlocked", err)
	}
}

func TestFetchPolicyCodes(t *testing.T) {
	ctx := context.Background()
	p := &netguard.Policy{BlockPrivate: true}
	for name, req := range map[string]FetchRequest{
		"loopback": {URL: "http://127.0.0.1:1/", Policy: p},
		"metadata": {URL: "http://169.254.169.254/latest/meta-data", Policy: p},
		"decimal":  {URL: "http://2130706433/", Policy: p},
		"proxy":    {URL: "https://93.184.216.34/", Policy: p, Proxy: "http://127.0.0.1:3128"},
		"session":  {URL: "https://93.184.216.34/", Session: "../../etc/passwd"},
	} {
		_, err := Fetch(ctx, req)
		want := CodeBlockedByPolicy
		if name == "session" {
			want = CodeInvalidURL
		}
		if got := ErrorCode(err); got != want {
			t.Errorf("%s: code = %q (%v), want %q", name, got, err, want)
		}
	}
}

func TestProxyAllowList(t *testing.T) {
	p := &netguard.Policy{BlockPrivate: true}
	testconf.Update(t, Configure, func(s *Settings) { s.ProxyAllow = []string{"proxy.corp:8080", "other.corp"} })
	for proxy, ok := range map[string]bool{
		"":                         true, // no proxy
		"http://proxy.corp:8080":   true,
		"http://other.corp:3128":   true, // host-only entry matches any port
		"http://evil.example:8080": false,
		"http://127.0.0.1:8080":    false,
		"file:///etc/passwd":       false,
	} {
		if got := checkProxy(p, proxy) == nil; got != ok {
			t.Errorf("checkProxy(%q) allowed=%v, want %v", proxy, got, ok)
		}
	}
	if checkProxy(nil, "http://evil.example") != nil {
		t.Error("no policy: proxy must be unrestricted (CLI default)")
	}
}

func TestFetchRedirectToDeniedHostRefused(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer origin.Close()
	// BlockPrivate off so the loopback origin is reachable; the redirect hop
	// is still vetted by the deny list.
	p := &netguard.Policy{Deny: []string{"169.254.169.254"}}
	_, err := Fetch(context.Background(), FetchRequest{URL: origin.URL, Policy: p})
	if !errors.Is(err, netguard.ErrBlocked) {
		t.Fatalf("redirect to denied host: err = %v, want ErrBlocked", err)
	}
}
