package fetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRobotsMatchPatterns(t *testing.T) {
	for _, c := range []struct {
		pattern, target string
		want            bool
	}{
		{"/fish", "/fish", true},
		{"/fish", "/fish.html", true},
		{"/fish", "/Fish.asp", false}, // case-sensitive
		{"/fish*", "/fish", true},
		{"/*.php", "/index.php?x=1", true},
		{"/*.php$", "/index.php", true},
		{"/*.php$", "/index.php?x=1", false},
		{"/a*b*c", "/aXbYc", true},
		{"/a*b*c$", "/aXbYcZ", false},
		{"/fish/", "/fish", false}, // trailing slash is significant
		{"/search?q=", "/search?q=cats", true},
		{"/search?q=", "/search", false},
		{"/$", "/", true},
		{"/$", "/x", false},
	} {
		if got := robotsMatch(c.pattern, c.target); got != c.want {
			t.Errorf("robotsMatch(%q, %q) = %v, want %v", c.pattern, c.target, got, c.want)
		}
	}
}

func TestRobotsGroupsAndLongestMatch(t *testing.T) {
	rf := parseRobots([]byte(`# comment
User-agent: googlebot
User-agent: webx
Disallow: /private/
Allow: /private/public
Crawl-delay: 2.5

User-agent: *
Disallow: /

Sitemap: https://example.com/sitemap.xml
`))
	for target, want := range map[string]bool{
		"/docs":           true,
		"/private/x":      false,
		"/private/public": true, // longer Allow beats Disallow
		"/private":        true, // "/private/" does not match "/private"
	} {
		if got := rf.allowed("webx", target); got != want {
			t.Errorf("webx %s: allowed=%v, want %v", target, got, want)
		}
	}
	if rf.allowed("otherbot", "/docs") {
		t.Error("* group Disallow:/ must apply to unnamed agents")
	}
	if d := rf.forAgent("webx").crawlDelay; d != 2500*time.Millisecond {
		t.Errorf("crawl-delay = %v, want 2.5s", d)
	}
	if len(rf.sitemaps) != 1 {
		t.Errorf("sitemaps = %v", rf.sitemaps)
	}
}

func TestRobotsTargetKeepsQueryAndTrailingSlash(t *testing.T) {
	u, _ := url.Parse("https://x.test/a/b/?q=1&r=2")
	if got := robotsTarget(u); got != "/a/b/?q=1&r=2" {
		t.Fatalf("target = %q, want path with trailing slash and query intact", got)
	}
	u2, _ := url.Parse("https://x.test")
	if got := robotsTarget(u2); got != "/" {
		t.Fatalf("empty path target = %q, want /", got)
	}
}

func robotsStatusServer(status int, body string, hits *atomic.Int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/robots.txt" {
			return
		}
		if hits != nil {
			hits.Add(1)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestRobotsServerErrorMeansDisallowAll(t *testing.T) {
	srv := robotsStatusServer(http.StatusServiceUnavailable, "", nil)
	defer srv.Close()
	u, _ := url.Parse(srv.URL + "/page")
	if NewRobotsChecker().Allowed(context.Background(), u) {
		t.Fatal("5xx robots.txt: RFC 9309 says assume complete disallow")
	}
}

func TestRobotsClientErrorMeansAllowAll(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusGone} {
		srv := robotsStatusServer(status, "", nil)
		u, _ := url.Parse(srv.URL + "/page")
		if !NewRobotsChecker().Allowed(context.Background(), u) {
			t.Errorf("%d robots.txt must allow everything", status)
		}
		srv.Close()
	}
}

func TestRobotsUnreachableMeansDisallowAll(t *testing.T) {
	srv := robotsStatusServer(200, "", nil)
	u, _ := url.Parse(srv.URL + "/page")
	srv.Close() // connection refused
	if NewRobotsChecker().Allowed(context.Background(), u) {
		t.Fatal("unreachable robots.txt must disallow")
	}
}

func TestRobotsQueryRulesAndCrawlDelayOverHTTP(t *testing.T) {
	srv := robotsStatusServer(200, "User-agent: *\nDisallow: /search?q=\nDisallow: /tmp/\nCrawl-delay: 3\n", nil)
	defer srv.Close()
	rc := NewRobotsChecker()
	check := func(p string) bool {
		u, _ := url.Parse(srv.URL + p)
		return rc.Allowed(context.Background(), u)
	}
	if check("/search?q=go") || !check("/search") || check("/tmp/x") || !check("/tmp") {
		t.Fatal("query / trailing-slash rules not honored")
	}
	u, _ := url.Parse(srv.URL + "/")
	if d := rc.CrawlDelay(context.Background(), u); d != 3*time.Second {
		t.Fatalf("CrawlDelay = %v, want 3s", d)
	}
}

func TestRobotsSingleflightAndCache(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		time.Sleep(50 * time.Millisecond) // widen the race window
		_, _ = w.Write([]byte("User-agent: *\nDisallow: /x\n"))
	}))
	defer srv.Close()
	rc := NewRobotsChecker()
	u, _ := url.Parse(srv.URL + "/y")
	var wg sync.WaitGroup
	for range 25 {
		wg.Add(1)
		go func() { defer wg.Done(); rc.Allowed(context.Background(), u) }()
	}
	wg.Wait()
	rc.Allowed(context.Background(), u)
	if got := hits.Load(); got != 1 {
		t.Fatalf("robots.txt fetched %d times, want 1 (singleflight + TTL cache)", got)
	}
}

func TestAIBotPolicyReusesParser(t *testing.T) {
	rf := parseRobots([]byte("User-agent: GPTBot\nDisallow: /\n\nUser-agent: *\nDisallow: /private\n"))
	got := aiBotPolicy(rf)
	if got["gptbot"] != "blocked" || got["claudebot"] != "allowed" {
		t.Fatalf("policy = %v", got)
	}
}
