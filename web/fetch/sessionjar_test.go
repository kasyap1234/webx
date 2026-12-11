package fetch

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestJar(t *testing.T) *sessionJar {
	t.Helper()
	return loadSessionJar(filepath.Join(t.TempDir(), "jar.json"))
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func names(cs []*http.Cookie) map[string]string {
	m := map[string]string{}
	for _, c := range cs {
		m[c.Name] = c.Value
	}
	return m
}

func TestJarRejectsForeignAndPublicSuffixDomains(t *testing.T) {
	j := newTestJar(t)
	u := mustURL(t, "https://app.example.com/")
	j.SetCookies(u, []*http.Cookie{
		{Name: "ok", Value: "1", Domain: "example.com"},
		{Name: "foreign", Value: "1", Domain: "other.com"},        // not our domain
		{Name: "suffix", Value: "1", Domain: "com"},               // public suffix
		{Name: "sibling", Value: "1", Domain: "evil.example.com"}, // not a parent of the host
	})
	got := names(j.Cookies(u))
	if len(got) != 1 || got["ok"] != "1" {
		t.Fatalf("stored = %v, want only ok", got)
	}
	if c := j.Cookies(mustURL(t, "https://x.other.com/")); len(c) != 0 {
		t.Fatalf("foreign cookie leaked: %v", c)
	}
	// github.io-style private suffix: a project page cannot set for the suffix.
	j.SetCookies(mustURL(t, "https://alice.github.io/"), []*http.Cookie{{Name: "pwn", Value: "1", Domain: "github.io"}})
	if c := j.Cookies(mustURL(t, "https://bob.github.io/")); len(c) != 0 {
		t.Fatalf("cookie set on public suffix github.io reached another tenant: %v", c)
	}
}

func TestJarHostOnlyPathSecureExpiry(t *testing.T) {
	j := newTestJar(t)
	now := time.Now()
	j.now = func() time.Time { return now }
	u := mustURL(t, "https://example.com/app/page")
	j.SetCookies(u, []*http.Cookie{
		{Name: "hostonly", Value: "1", Path: "/"},                    // no Domain → exact host only
		{Name: "dom", Value: "1", Domain: ".example.com", Path: "/"}, // matches subdomains
		{Name: "scoped", Value: "1", Path: "/app"},                   // path-scoped
		{Name: "sec", Value: "1", Secure: true},                      // https only
		{Name: "short", Value: "1", MaxAge: 60},                      // expires
		{Name: "default-path", Value: "1"},                           // default path = /app
	})
	if got := names(j.Cookies(mustURL(t, "https://sub.example.com/app"))); got["hostonly"] != "" || got["dom"] == "" {
		t.Fatalf("subdomain cookies = %v: host-only must not match, domain cookie must", got)
	}
	if got := names(j.Cookies(mustURL(t, "https://example.com/other"))); got["scoped"] != "" || got["default-path"] != "" || got["hostonly"] == "" {
		t.Fatalf("/other cookies = %v: /app-scoped cookies must not be sent", got)
	}
	if got := names(j.Cookies(mustURL(t, "https://example.com/app/x"))); got["scoped"] == "" || got["sec"] == "" {
		t.Fatalf("/app/x cookies = %v: scoped+secure should match over https", got)
	}
	if got := names(j.Cookies(mustURL(t, "http://example.com/app/x"))); got["sec"] != "" {
		t.Fatalf("secure cookie sent over http: %v", got)
	}
	now = now.Add(2 * time.Minute)
	if got := names(j.Cookies(u)); got["short"] != "" {
		t.Fatalf("expired cookie still sent: %v", got)
	}
}

func TestJarSecureCookieFromHTTPIgnoredAndDeletion(t *testing.T) {
	j := newTestJar(t)
	j.SetCookies(mustURL(t, "http://example.com/"), []*http.Cookie{{Name: "s", Value: "1", Secure: true}})
	if len(j.Cookies(mustURL(t, "https://example.com/"))) != 0 {
		t.Fatal("Secure cookie accepted from a plain-http response")
	}
	u := mustURL(t, "https://example.com/")
	j.SetCookies(u, []*http.Cookie{{Name: "k", Value: "1"}})
	j.SetCookies(u, []*http.Cookie{{Name: "k", MaxAge: -1}})
	if len(j.Cookies(u)) != 0 {
		t.Fatal("MaxAge<0 must delete the cookie")
	}
}

func TestJarPersistsAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "jar.json")
	j := loadSessionJar(path)
	u := mustURL(t, "https://example.com/")
	j.SetCookies(u, []*http.Cookie{{Name: "cf_clearance", Value: "abc", Expires: time.Now().Add(time.Hour)}})

	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("jar file: err=%v mode=%v, want 0600", err, st)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
	reloaded := loadSessionJar(path)
	if got := names(reloaded.Cookies(u)); got["cf_clearance"] != "abc" {
		t.Fatalf("reloaded jar = %v", got)
	}
}

func TestOpenSessionJarValidatesNameAndSharesInstance(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, bad := range []string{"", "../x", "a/b", "a.b", "name with space", string(make([]byte, 65))} {
		if _, err := openSessionJar(bad); err == nil {
			t.Errorf("session name %q accepted", bad)
		}
	}
	a, err := openSessionJar("good_name-1")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := openSessionJar("good_name-1"); a != b {
		t.Fatal("one jar instance per session per process — concurrent fetches would lose updates")
	}
}
