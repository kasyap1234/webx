package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

// stubResolver answers from a script, one answer per call.
type stubResolver struct {
	answers [][]netip.Addr
	err     error
	calls   int
}

func (s *stubResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	if s.err != nil {
		return nil, s.err
	}
	i := min(s.calls, len(s.answers)-1)
	s.calls++
	return s.answers[i], nil
}

func addrs(ss ...string) []netip.Addr {
	out := make([]netip.Addr, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParseAddr(s)
	}
	return out
}

func TestCheckURLBlocksLiteralAndLegacyAddresses(t *testing.T) {
	p := &Policy{BlockPrivate: true, Resolver: &stubResolver{err: errors.New("must not resolve")}}
	for _, u := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://127.0.0.1:6379/",
		"http://10.0.0.5/",
		"http://192.168.1.1/",
		"http://[::1]/",
		"http://0.0.0.0/",
		"http://240.0.0.1/",
		"http://100.64.0.1/",
		"http://[::ffff:127.0.0.1]/",   // IPv4-mapped IPv6
		"http://[::ffff:a9fe:a9fe]/",   // mapped 169.254.169.254
		"http://[64:ff9b::a9fe:a9fe]/", // NAT64 to metadata
		"http://[2002:7f00:1::]/",      // 6to4 wrapping 127.0.0.1
		"http://2130706433/",           // decimal 127.0.0.1
		"http://127.1/",                // short form
		"http://0177.0.0.1/",           // octal
		"http://0x7f.0.0.1/",           // hex
		"http://0x7f000001/",           // hex single
		"http://localhost/admin",       // loopback name, no DNS needed
		"http://api.localhost/",        // *.localhost
		"http://localhost./",           // trailing dot
		"http://[fe80::1]/",            // link-local
		"http://[fd00::1]/",            // ULA
		"http://224.0.0.1/",            // multicast
	} {
		if err := p.CheckURL(context.Background(), u); !errors.Is(err, ErrBlocked) {
			t.Errorf("CheckURL(%s) = %v, want ErrBlocked", u, err)
		}
	}
}

func TestCheckURLAllowsPublic(t *testing.T) {
	p := &Policy{BlockPrivate: true, Resolver: &stubResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}}
	for _, u := range []string{"https://93.184.216.34/", "https://example.com/x?y=1"} {
		if err := p.CheckURL(context.Background(), u); err != nil {
			t.Errorf("CheckURL(%s) refused: %v", u, err)
		}
	}
}

func TestCheckURLFailsClosedOnDNSError(t *testing.T) {
	p := &Policy{BlockPrivate: true, Resolver: &stubResolver{err: &net.DNSError{Err: "no such host", Name: "nope.invalid"}}}
	if err := p.CheckURL(context.Background(), "http://nope.invalid/"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("DNS failure = %v, want refusal", err)
	}
	empty := &Policy{BlockPrivate: true, Resolver: &stubResolver{answers: [][]netip.Addr{nil}}}
	if err := empty.CheckURL(context.Background(), "http://empty.example/"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("empty answer = %v, want refusal", err)
	}
}

func TestCheckURLRefusesMixedAnswers(t *testing.T) {
	p := &Policy{BlockPrivate: true, Resolver: &stubResolver{answers: [][]netip.Addr{addrs("93.184.216.34", "10.0.0.1")}}}
	if err := p.CheckURL(context.Background(), "http://mixed.example/"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("mixed answers = %v, want refusal", err)
	}
}

func TestCheckURLSchemeAndDomainLists(t *testing.T) {
	pub := &stubResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}
	p := &Policy{Allow: []string{"docs.example.com"}, Deny: []string{"evil.docs.example.com"}, Resolver: pub}
	cases := map[string]bool{
		"file:///etc/passwd":                  false,
		"ftp://docs.example.com/":             false,
		"https://other.com/":                  false,
		"https://api.docs.example.com/":       true,
		"https://docs.example.com/":           true,
		"https://evil.docs.example.com/":      false,
		"https://x.evil.docs.example.com/":    false,
		"https://notdocs.example.com.attack/": false,
	}
	for u, want := range cases {
		if got := p.CheckURL(context.Background(), u) == nil; got != want {
			t.Errorf("CheckURL(%s) allowed=%v, want %v", u, got, want)
		}
	}
}

func TestNilPolicyAllowsEverything(t *testing.T) {
	var p *Policy
	if err := p.CheckURL(context.Background(), "http://127.0.0.1/"); err != nil {
		t.Fatalf("nil policy refused: %v", err)
	}
	if err := p.Control("tcp", "127.0.0.1:80", nil); err != nil {
		t.Fatalf("nil policy Control refused: %v", err)
	}
	if p.Dialer(time.Second).Control != nil {
		t.Fatal("nil policy dialer must be unguarded")
	}
}

// TestRebindingDefeatedAtDial models DNS rebinding: the pre-flight lookup
// returns a public address, the dial-time lookup a private one. CheckURL
// passes — only the Control hook, which sees the dialled IP, can stop it.
func TestRebindingDefeatedAtDial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("internal secret"))
	}))
	defer srv.Close()

	rs := &stubResolver{answers: [][]netip.Addr{addrs("93.184.216.34"), addrs("127.0.0.1")}}
	p := &Policy{BlockPrivate: true, Resolver: rs}
	if err := p.CheckURL(context.Background(), "http://rebind.example/"); err != nil {
		t.Fatalf("first (public) lookup refused: %v", err)
	}
	// The dial-time resolution now yields loopback: connect to it directly.
	tr := &http.Transport{DialContext: p.Dialer(2 * time.Second).DialContext}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("dial to loopback succeeded — rebinding not defeated")
	}
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("dial error = %v, want ErrBlocked", err)
	}
}

func TestControlAllowsPublicAndUnguardedPolicy(t *testing.T) {
	p := &Policy{BlockPrivate: true}
	if err := p.Control("tcp", "93.184.216.34:443", nil); err != nil {
		t.Fatalf("public dial refused: %v", err)
	}
	if err := p.Control("tcp", "[::ffff:10.0.0.1]:80", nil); !errors.Is(err, ErrBlocked) {
		t.Fatalf("mapped private dial = %v, want refusal", err)
	}
	open := &Policy{BlockPrivate: false}
	if err := open.Control("tcp", "127.0.0.1:80", nil); err != nil {
		t.Fatalf("BlockPrivate=false must not guard dials: %v", err)
	}
}

func TestCheckRedirectBlocksMetadata(t *testing.T) {
	p := &Policy{BlockPrivate: true, Resolver: &stubResolver{answers: [][]netip.Addr{addrs("93.184.216.34")}}}
	req, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data", nil)
	if err := p.CheckRedirect(req, []*http.Request{{}}); !errors.Is(err, ErrBlocked) {
		t.Fatalf("redirect to metadata = %v, want refusal", err)
	}
	ok, _ := http.NewRequest(http.MethodGet, "https://example.com/next", nil)
	if err := p.CheckRedirect(ok, []*http.Request{{}}); err != nil {
		t.Fatalf("public redirect refused: %v", err)
	}
	if err := p.CheckRedirect(ok, make([]*http.Request, maxRedirects)); err == nil {
		t.Fatal("redirect loop not capped")
	}
}

// TestRedirectChainEndToEnd drives a real client: a public-looking origin
// that 302s to a private address must be refused mid-chain.
func TestRedirectChainEndToEnd(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer origin.Close()
	// BlockPrivate off for the first hop's dial (origin is loopback), but the
	// redirect check uses a strict policy.
	strict := &Policy{BlockPrivate: true, Resolver: &stubResolver{err: errors.New("unused")}}
	c := &http.Client{CheckRedirect: strict.CheckRedirect}
	resp, err := c.Get(origin.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("redirect to metadata followed")
	}
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("err = %v, want ErrBlocked", err)
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("WEBX_BLOCK_PRIVATE", "off")
	t.Setenv("WEBX_ALLOW_DOMAINS", " A.com , ,b.org")
	t.Setenv("WEBX_DENY_DOMAINS", "x.io")
	p := FromEnv()
	if p.BlockPrivate || len(p.Allow) != 2 || p.Allow[0] != "a.com" || len(p.Deny) != 1 {
		t.Fatalf("FromEnv = %+v", p)
	}
	t.Setenv("WEBX_BLOCK_PRIVATE", "")
	if !FromEnv().BlockPrivate {
		t.Fatal("BlockPrivate must default on")
	}
}
