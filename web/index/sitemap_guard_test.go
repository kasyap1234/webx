package index

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kasyap1234/webx/web/netguard"
)

const metadataURL = "http://169.254.169.254/latest/meta-data/"

func discoverErr(t *testing.T, base string, p *netguard.Policy) error {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	_, err = DiscoverURLsWith(context.Background(), u, 10, DiscoverOptions{Policy: p})
	if err == nil {
		t.Fatal("discovery must not succeed against a refused target")
	}
	return err
}

// The dialer refuses the metadata address before any packet leaves, so this
// is offline-safe: a guarded run never reaches robots.txt or sitemap.xml.
func TestDiscoverRefusesMetadataHost(t *testing.T) {
	err := discoverErr(t, "http://169.254.169.254", &netguard.Policy{BlockPrivate: true})
	if !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("want a policy refusal, got: %v", err)
	}
}

// A sitemap that redirects to the metadata service is refused at the
// redirect hop even when the first (loopback) hop is allowed.
func TestDiscoverRefusesSitemapRedirectToMetadata(t *testing.T) {
	var sawMetadata bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Host, "169.254.169.254") {
			sawMetadata = true
		}
		if r.URL.Path == "/sitemap.xml" {
			http.Redirect(w, r, metadataURL, http.StatusFound)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	p := &netguard.Policy{Deny: []string{"169.254.169.254"}}
	err := discoverErr(t, srv.URL, p)
	if !strings.Contains(err.Error(), "denied") {
		t.Fatalf("redirect to metadata must be refused by policy, got: %v", err)
	}
	if sawMetadata {
		t.Fatal("request reached the metadata host")
	}
}

func TestDiscoverURLsWrapperStillWorksUnguarded(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sitemap.xml" {
			_, _ = w.Write([]byte(`<urlset><url><loc>` + srv.URL + `/a</loc></url></urlset>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL)
	urls, err := DiscoverURLs(context.Background(), base, 10)
	if err != nil || len(urls) != 1 {
		t.Fatalf("urls=%v err=%v", urls, err)
	}
}
