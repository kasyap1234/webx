package fetch

// sessionjar.go — persistent, RFC 6265 cookie jar behind --session. Keeps a
// cf_clearance or login cookie alive between runs. Domain matching honors
// the public-suffix list (a page on a.github.io cannot set cookies for
// github.io), Path/Secure/expiry are enforced, writes are atomic, and one
// jar instance exists per session per process so concurrent fetches never
// clobber each other's updates.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"
)

var sessionNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// sessionsDir is where named cookie jars persist across runs.
func sessionsDir() string {
	if d, err := os.UserHomeDir(); err == nil {
		return filepath.Join(d, ".webx", "sessions")
	}
	return filepath.Join(os.TempDir(), "webx-sessions")
}

// openJars holds one jar per session name for the life of the process.
var openJars = newLRU[string, *sessionJar](64, nil)

// openSessionJar returns the process-wide jar for a session name, or an
// error when the name could escape the sessions directory.
func openSessionJar(name string) (*sessionJar, error) {
	if !sessionNameRe.MatchString(name) {
		return nil, fmt.Errorf("invalid session name %q: want 1-64 chars of [A-Za-z0-9_-]", name)
	}
	return openJars.GetOrAdd(name, func() *sessionJar {
		return loadSessionJar(filepath.Join(sessionsDir(), name+".json"))
	}), nil
}

// storedCookie is one cookie with the RFC 6265 attributes http.Cookie
// cannot carry (host-only) in a stable on-disk shape.
type storedCookie struct {
	Name     string    `json:"name"`
	Value    string    `json:"value"`
	Domain   string    `json:"domain"`
	Path     string    `json:"path"`
	HostOnly bool      `json:"host_only,omitempty"`
	Secure   bool      `json:"secure,omitempty"`
	HTTPOnly bool      `json:"http_only,omitempty"`
	Expires  time.Time `json:"expires,omitempty"` // zero = session cookie
}

func (c *storedCookie) key() string { return c.Domain + ";" + c.Path + ";" + c.Name }

func (c *storedCookie) expired(now time.Time) bool {
	return !c.Expires.IsZero() && !c.Expires.After(now)
}

type sessionJar struct {
	path string
	mu   sync.Mutex
	jar  map[string]*storedCookie
	now  func() time.Time
}

func loadSessionJar(p string) *sessionJar {
	j := &sessionJar{path: p, jar: map[string]*storedCookie{}, now: time.Now}
	data, err := os.ReadFile(p)
	if err != nil {
		return j
	}
	var stored []*storedCookie
	if json.Unmarshal(data, &stored) != nil {
		return j // unreadable/legacy file: start clean, next save replaces it
	}
	for _, c := range stored {
		if !c.expired(j.now()) {
			j.jar[c.key()] = c
		}
	}
	return j
}

// SetCookies implements http.CookieJar.
func (j *sessionJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	j.mu.Lock()
	defer j.mu.Unlock()
	changed := false
	for _, c := range cookies {
		sc, ok := j.accept(u, c)
		if !ok {
			continue
		}
		if sc.expired(j.now()) {
			delete(j.jar, sc.key())
		} else {
			j.jar[sc.key()] = sc
		}
		changed = true
	}
	if changed {
		j.saveLocked()
	}
}

// accept applies the RFC 6265 §5.3 storage rules, returning the cookie to
// store or false when it must be ignored.
func (j *sessionJar) accept(u *url.URL, c *http.Cookie) (*storedCookie, bool) {
	host := strings.ToLower(u.Hostname())
	if host == "" || c.Name == "" {
		return nil, false
	}
	if c.Secure && u.Scheme != "https" {
		return nil, false
	}
	sc := &storedCookie{
		Name: c.Name, Value: c.Value, Secure: c.Secure, HTTPOnly: c.HttpOnly,
		Path: cookiePath(c.Path, u.Path),
	}
	if !resolveCookieDomain(sc, host, c.Domain) {
		return nil, false
	}
	switch {
	case c.MaxAge < 0:
		sc.Expires = time.Unix(1, 0) // delete
	case c.MaxAge > 0:
		sc.Expires = j.now().Add(time.Duration(c.MaxAge) * time.Second)
	case !c.Expires.IsZero():
		sc.Expires = c.Expires
	}
	return sc, true
}

// resolveCookieDomain sets sc.Domain/HostOnly from the Domain attribute,
// refusing domains the request host does not belong to and public suffixes.
func resolveCookieDomain(sc *storedCookie, host, attr string) bool {
	d := strings.ToLower(strings.TrimPrefix(attr, "."))
	if d == "" {
		sc.Domain, sc.HostOnly = host, true
		return true
	}
	if net.ParseIP(host) != nil {
		if d != host {
			return false
		}
		sc.Domain, sc.HostOnly = host, true
		return true
	}
	if !domainMatches(host, d) {
		return false
	}
	if suffix, _ := publicsuffix.PublicSuffix(d); suffix == d {
		if d != host {
			return false // cookie for a whole public suffix, e.g. ".co.uk"
		}
		sc.Domain, sc.HostOnly = host, true
		return true
	}
	sc.Domain = d
	return true
}

// cookiePath is RFC 6265 §5.1.4: an explicit absolute Path, else the
// directory of the request path.
func cookiePath(attr, reqPath string) string {
	if strings.HasPrefix(attr, "/") {
		return attr
	}
	if !strings.HasPrefix(reqPath, "/") || reqPath == "/" {
		return "/"
	}
	if i := strings.LastIndexByte(reqPath, '/'); i > 0 {
		return reqPath[:i]
	}
	return "/"
}

// Cookies implements http.CookieJar: the cookies to send to u, most
// specific path first.
func (j *sessionJar) Cookies(u *url.URL) []*http.Cookie {
	j.mu.Lock()
	defer j.mu.Unlock()
	host := strings.ToLower(u.Hostname())
	reqPath := u.EscapedPath()
	if reqPath == "" {
		reqPath = "/"
	}
	now := j.now()
	var match []*storedCookie
	for _, c := range j.jar {
		switch {
		case c.expired(now), c.Secure && u.Scheme != "https":
		case c.HostOnly && host != c.Domain, !c.HostOnly && !domainMatches(host, c.Domain):
		case !pathMatches(reqPath, c.Path):
		default:
			match = append(match, c)
		}
	}
	sort.Slice(match, func(a, b int) bool {
		if len(match[a].Path) != len(match[b].Path) {
			return len(match[a].Path) > len(match[b].Path)
		}
		return match[a].Name < match[b].Name
	})
	out := make([]*http.Cookie, len(match))
	for i, c := range match {
		out[i] = &http.Cookie{Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path,
			Secure: c.Secure, HttpOnly: c.HTTPOnly, Expires: c.Expires}
	}
	return out
}

// domainMatches is RFC 6265 §5.1.3 — equal, or host ends in ".domain".
func domainMatches(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain) && net.ParseIP(host) == nil
}

// pathMatches is RFC 6265 §5.1.4.
func pathMatches(reqPath, cookiePath string) bool {
	if reqPath == cookiePath {
		return true
	}
	if !strings.HasPrefix(reqPath, cookiePath) {
		return false
	}
	return strings.HasSuffix(cookiePath, "/") || reqPath[len(cookiePath)] == '/'
}

// saveLocked persists live cookies atomically: write a sibling temp file,
// then rename, so a crash never leaves a truncated jar.
func (j *sessionJar) saveLocked() {
	now := j.now()
	live := make([]*storedCookie, 0, len(j.jar))
	for k, c := range j.jar {
		if c.expired(now) {
			delete(j.jar, k)
			continue
		}
		live = append(live, c)
	}
	sort.Slice(live, func(a, b int) bool { return live[a].key() < live[b].key() })
	data, err := json.Marshal(live)
	if err != nil {
		return
	}
	dir := filepath.Dir(j.path)
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, path.Base(j.path)+".*.tmp")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Chmod(tmp.Name(), 0o600) != nil || os.Rename(tmp.Name(), j.path) != nil {
		os.Remove(tmp.Name())
	}
}
