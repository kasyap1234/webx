package fetch

import (
	"net"
	"net/url"
	"strings"
)

// trackingParams are query keys that never change what a page contains.
var trackingParams = []string{"utm_", "gclid", "fbclid", "msclkid", "mc_cid", "mc_eid"}

// NormalizeURL returns the canonical dedup key for an http(s) URL, or ""
// when raw is not a fetchable page URL. Two spellings of one page collapse
// to one key:
//
//   - scheme and host lowercased, default port dropped, a leading "www."
//     removed, trailing dot on the host removed
//   - fragment removed; empty path becomes "/", a trailing slash on any
//     other path is dropped
//   - query kept (it selects content) but with tracking parameters removed
//     and keys sorted
//
// The result is a comparison key, not a URL to fetch: fetch the original.
// Every crawler and indexer should dedup through this one function so they
// agree on what "the same page" means.
func NormalizeURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	host = strings.TrimPrefix(host, "www.")
	if port := u.Port(); port != "" && !isDefaultPort(u.Scheme, port) {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]" // bare IPv6 literal
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = host
	u.User = nil
	u.Fragment, u.RawFragment = "", ""
	if u.Path == "" {
		u.Path = "/"
	} else if u.Path != "/" {
		u.Path = strings.TrimSuffix(u.Path, "/")
		u.RawPath = ""
	}
	u.RawQuery = cleanQuery(u.Query())
	return u.String()
}

func isDefaultPort(scheme, port string) bool {
	return scheme == "http" && port == "80" || scheme == "https" && port == "443"
}

// cleanQuery re-encodes q without tracking parameters; Encode sorts keys.
func cleanQuery(q url.Values) string {
	for k := range q {
		for _, p := range trackingParams {
			if strings.HasPrefix(strings.ToLower(k), p) {
				delete(q, k)
				break
			}
		}
	}
	return q.Encode()
}
