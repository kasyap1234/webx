package fetch

// robots.go — RFC 9309 Robots Exclusion Protocol. One parser and one
// checker serve every consumer (crawl, indexer, agent-ready probe):
//
//   - 2xx → parse; 4xx → no robots (everything allowed); 5xx / network
//     failure → "unreachable", which the RFC says to treat as disallow-all.
//   - Matching uses the path *and query* with no normalization that could
//     lose a trailing slash; longest pattern wins, Allow beats Disallow on
//     ties; `*` and `$` are the only metacharacters.
//   - Crawl-delay (a de-facto extension) and Sitemap lines are surfaced.
//   - Per-origin results are cached with a TTL; concurrent first lookups for
//     one origin share a single fetch (singleflight).

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/kasyap1234/webx/web/netguard"
)

const (
	robotsAgent      = "webx"
	robotsMaxBytes   = 512 << 10 // RFC 9309 §2.5: parse at least 500 KiB
	robotsTTL        = time.Hour // RFC 9309 §2.4: don't cache past 24h
	robotsFailureTTL = 30 * time.Second
	robotsTimeout    = 10 * time.Second
	robotsCacheSize  = 1024
	maxCrawlDelay    = time.Minute // a hostile Crawl-delay must not stall a crawl forever
)

type robotRule struct {
	pattern string
	allow   bool
}

// robotGroup is the merged rule set for one user-agent token.
type robotGroup struct {
	rules      []robotRule
	crawlDelay time.Duration
}

// robotsFile is a parsed robots.txt.
type robotsFile struct {
	present  bool                   // a robots.txt was actually served and parsed
	denyAll  bool                   // robots.txt unreachable: assume complete disallow
	groups   map[string]*robotGroup // lowercased UA token → rules
	sitemaps []string
}

var allowAllRobots = &robotsFile{}

// parseRobots parses robots.txt per RFC 9309 §2.2: consecutive User-agent
// lines share one group, groups for the same token merge, unknown lines are
// ignored.
func parseRobots(body []byte) *robotsFile {
	rf := &robotsFile{present: true, groups: map[string]*robotGroup{}}
	var current []*robotGroup
	inRules := false
	text := strings.TrimPrefix(string(body), "\xef\xbb\xbf") // UTF-8 BOM
	for _, raw := range strings.Split(text, "\n") {
		line := raw
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		field, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		field, val = strings.ToLower(strings.TrimSpace(field)), strings.TrimSpace(val)
		switch field {
		case "user-agent":
			if inRules {
				current, inRules = nil, false
			}
			current = append(current, rf.group(strings.ToLower(val)))
		case "allow", "disallow":
			inRules = true
			if val == "" {
				continue // empty Disallow/Allow carries no restriction
			}
			for _, g := range current {
				g.rules = append(g.rules, robotRule{pattern: robotsCanonical(val), allow: field == "allow"})
			}
		case "crawl-delay":
			inRules = true
			if secs, err := strconv.ParseFloat(val, 64); err == nil && secs > 0 {
				d := min(time.Duration(secs*float64(time.Second)), maxCrawlDelay)
				for _, g := range current {
					g.crawlDelay = d
				}
			}
		case "sitemap":
			if val != "" {
				rf.sitemaps = append(rf.sitemaps, val)
			}
		}
	}
	return rf
}

func (rf *robotsFile) group(token string) *robotGroup {
	g, ok := rf.groups[token]
	if !ok {
		g = &robotGroup{}
		rf.groups[token] = g
	}
	return g
}

// forAgent selects the group for a product token: its own group when the
// file names it, else the "*" group, else nil (no restrictions).
func (rf *robotsFile) forAgent(agent string) *robotGroup {
	if g, ok := rf.groups[strings.ToLower(agent)]; ok {
		return g
	}
	return rf.groups["*"]
}

// allowed reports whether agent may fetch target (path plus "?query").
func (rf *robotsFile) allowed(agent, target string) bool {
	if rf.denyAll {
		return false
	}
	g := rf.forAgent(agent)
	return g == nil || g.allowed(target)
}

// allowed applies longest-match-wins, Allow beating Disallow on ties.
func (g *robotGroup) allowed(target string) bool {
	best, allow := -1, true
	for _, r := range g.rules {
		if !robotsMatch(r.pattern, target) {
			continue
		}
		if n := len(r.pattern); n > best || n == best && r.allow {
			best, allow = n, r.allow
		}
	}
	return allow
}

// robotsMatch matches a robots pattern (`*` wildcard, trailing `$` anchor)
// against s as a prefix, without allocating.
func robotsMatch(pattern, s string) bool {
	anchored := strings.HasSuffix(pattern, "$")
	if anchored {
		pattern = pattern[:len(pattern)-1]
	}
	first, rest, wild := strings.Cut(pattern, "*")
	if !strings.HasPrefix(s, first) {
		return false
	}
	s = s[len(first):]
	if !wild {
		return !anchored || s == ""
	}
	for {
		part, tail, more := strings.Cut(rest, "*")
		if !more {
			if anchored {
				return strings.HasSuffix(s, part)
			}
			return strings.Contains(s, part)
		}
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s, rest = s[i+len(part):], tail
	}
}

// robotsTarget is the string rules match against: escaped path plus query.
// The path is deliberately not cleaned — "/a/" and "/a" are different
// resources and rules may single out the trailing slash.
func robotsTarget(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	return robotsCanonical(p)
}

// robotsCanonical applies RFC 9309 §2.2.2 canonicalization to a rule pattern
// or match target so both sides compare in one form: non-ASCII bytes are
// percent-encoded (UTF-8), existing escapes get uppercase hex, and escapes of
// unreserved characters are decoded. Reserved escapes such as %2F stay
// encoded — "/a%2fb" and "/a/b" are different resources.
func robotsCanonical(s string) string {
	clean := true
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 0x80 || c == '%' {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			v := unhex(s[i+1])<<4 | unhex(s[i+2])
			if isUnreserved(v) {
				b.WriteByte(v)
			} else {
				b.WriteByte('%')
				b.WriteByte(hex[v>>4])
				b.WriteByte(hex[v&15])
			}
			i += 2
		case c >= 0x80:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

func isUnreserved(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// RobotsChecker answers robots.txt questions per origin, with a bounded
// TTL cache and singleflight so a burst of workers fetches each file once.
type RobotsChecker struct {
	client *http.Client
	cache  *lruCache[string, *robotsFile]
	flight singleflight.Group
}

// NewRobotsChecker returns an unguarded checker (CLI use).
func NewRobotsChecker() *RobotsChecker { return NewGuardedRobotsChecker(nil) }

// NewGuardedRobotsChecker routes robots fetches through the SSRF policy.
func NewGuardedRobotsChecker(p *netguard.Policy) *RobotsChecker {
	return newRobotsChecker(NewClient(ClientOptions{Timeout: robotsTimeout, Policy: p}))
}

func newRobotsChecker(c *http.Client) *RobotsChecker {
	return &RobotsChecker{client: c, cache: newLRU[string, *robotsFile](robotsCacheSize, nil)}
}

// Allowed reports whether robots.txt permits webx to fetch u — the
// caller's obligation under --respect-robots.
func (rc *RobotsChecker) Allowed(ctx context.Context, u *url.URL) bool {
	return rc.file(ctx, u).allowed(robotsAgent, robotsTarget(u))
}

// CrawlDelay returns the host's requested delay between requests (0 when
// unspecified). Callers pace themselves with max(theirRate, delay).
func (rc *RobotsChecker) CrawlDelay(ctx context.Context, u *url.URL) time.Duration {
	rf := rc.file(ctx, u)
	if g := rf.forAgent(robotsAgent); g != nil {
		return g.crawlDelay
	}
	return 0
}

// Sitemaps returns the Sitemap: URLs the host declares.
func (rc *RobotsChecker) Sitemaps(ctx context.Context, u *url.URL) []string {
	return rc.file(ctx, u).sitemaps
}

// file returns the cached or freshly fetched robots.txt for u's origin.
func (rc *RobotsChecker) file(ctx context.Context, u *url.URL) *robotsFile {
	origin := strings.ToLower(u.Scheme + "://" + u.Host)
	if rf, ok := rc.cache.Get(origin); ok {
		return rf
	}
	v, _, _ := rc.flight.Do(origin, func() (any, error) {
		rf, ttl := rc.fetch(context.WithoutCancel(ctx), origin)
		rc.cache.Add(origin, rf, ttl)
		return rf, nil
	})
	return v.(*robotsFile)
}

// fetch downloads origin/robots.txt and maps the outcome to rules plus a
// cache lifetime — failures are remembered only briefly so a blip does not
// lock a host out for an hour.
func (rc *RobotsChecker) fetch(ctx context.Context, origin string) (*robotsFile, time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, robotsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/robots.txt", nil)
	if err != nil {
		return allowAllRobots, robotsTTL
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	signBotRequest(req)
	resp, err := rc.client.Do(req)
	if err != nil {
		return &robotsFile{denyAll: true}, robotsFailureTTL
	}
	defer drainClose(resp.Body)
	switch {
	case resp.StatusCode >= 500:
		return &robotsFile{denyAll: true}, robotsFailureTTL
	case resp.StatusCode != http.StatusOK:
		return allowAllRobots, robotsTTL // 4xx: no robots.txt exists
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, robotsMaxBytes))
	if err != nil {
		return &robotsFile{denyAll: true}, robotsFailureTTL
	}
	return parseRobots(body), robotsTTL
}

// drainClose reads a little of body before closing so the connection can go
// back to the pool instead of being torn down.
func drainClose(body io.ReadCloser) {
	_, _ = io.CopyN(io.Discard, body, 4<<10)
	_ = body.Close()
}
