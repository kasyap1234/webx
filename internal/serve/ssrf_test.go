package serve

import (
	"context"
	"net"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/kasyap1234/webx/web/netguard"
)

// The guard fails closed on DNS errors, so handler tests that scrape
// fictional hosts need them to resolve. RFC 2606 reserves .example: it can
// never be real, so tests map it to a public address; every other name still
// hits the real resolver.
func init() {
	netguard.DefaultResolver = exampleResolver{real: net.DefaultResolver}
}

type exampleResolver struct{ real netguard.Resolver }

func (r exampleResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if strings.HasSuffix(host, ".example") {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	return r.real.LookupNetIP(ctx, network, host)
}

func TestGuardBlocksPrivateIPs(t *testing.T) {
	g := NewTargetGuard(&netguard.Policy{BlockPrivate: true})
	for _, u := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://127.0.0.1:6379/",
		"http://localhost/admin",
		"http://10.0.0.5/",
		"http://192.168.1.1/",
		"http://[::1]/",
		"http://2130706433/",
		"http://127.1/",
		"http://[::ffff:127.0.0.1]/",
	} {
		if err := g.CheckURL(u); err == nil {
			t.Errorf("CheckURL(%s) allowed — want refused", u)
		}
	}
}

func TestGuardSchemeAndPolicy(t *testing.T) {
	g := NewTargetGuard(&netguard.Policy{BlockPrivate: true})
	if err := g.CheckURL("file:///etc/passwd"); err == nil {
		t.Error("file:// scheme allowed")
	}
	if err := g.CheckURL("ftp://x/"); err == nil {
		t.Error("ftp:// scheme allowed")
	}

	g2 := &TargetGuard{policy: &netguard.Policy{Deny: []string{"evil.com"}}}
	if err := g2.CheckURL("http://evil.com/"); err == nil {
		t.Error("deny-listed domain allowed")
	}
	if err := g2.CheckURL("http://sub.evil.com/"); err == nil {
		t.Error("deny-listed subdomain allowed")
	}

	g3 := &TargetGuard{policy: &netguard.Policy{Allow: []string{"docs.example.com"}}}
	if err := g3.CheckURL("https://other.com/"); err == nil {
		t.Error("non-allow-listed domain allowed under allow policy")
	}
	if err := g3.CheckURL("https://api.docs.example.com/"); err != nil {
		t.Errorf("allow-list subdomain refused: %v", err)
	}
}

func TestGuardPublicPasses(t *testing.T) {
	g := NewTargetGuard(&netguard.Policy{BlockPrivate: true})
	// Literal public IP — no DNS needed, deterministic.
	if err := g.CheckURL("https://93.184.216.34/"); err != nil {
		t.Errorf("public IP refused: %v", err)
	}
}

func TestGuardFailsClosedOnDNSError(t *testing.T) {
	g := NewTargetGuard(&netguard.Policy{BlockPrivate: true})
	if err := g.CheckURL("http://definitely-not-a-real-host.invalid/"); err == nil {
		t.Error("unresolvable host allowed — DNS failure must fail closed")
	}
}

func TestScrapeGuardBlocksSSRF(t *testing.T) {
	s := newServer(t, nil)
	req := httptest.NewRequest("POST", "/scrape",
		strings.NewReader(`{"url":"http://169.254.169.254/"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("SSRF target got %d, want 403", rec.Code)
	}
}

func TestScrapeGuardOptOut(t *testing.T) {
	s := newServerWith(t, nil, Options{Policy: &netguard.Policy{}})
	req := httptest.NewRequest("POST", "/scrape",
		strings.NewReader(`{"url":"http://127.0.0.1:1/"}`)) // refused by fetcher, not guard
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	// With the guard off the request reaches the fetcher — any code but 403
	// proves the guard didn't veto it.
	if rec.Code == 403 {
		t.Fatal("guard vetoed with WEBX_BLOCK_PRIVATE=0")
	}
}
