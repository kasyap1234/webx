package render

import (
	"net/http"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// cookieParams converts net/http cookies to CDP parameters. CDP rejects a
// cookie that has neither Domain nor URL, and host-only cookies (empty
// Domain) must stay host-only — so those are scoped by pageURL instead of
// being given a Domain (which would widen them to subdomains). Cookies that
// can't be scoped at all (no Domain, no pageURL) are skipped.
func cookieParams(cookies []*http.Cookie, pageURL string) []*proto.NetworkCookieParam {
	out := make([]*proto.NetworkCookieParam, 0, len(cookies))
	for _, c := range cookies {
		if c == nil || c.Name == "" {
			continue
		}
		p := &proto.NetworkCookieParam{
			Name: c.Name, Value: c.Value, Path: c.Path,
			Secure: c.Secure, HTTPOnly: c.HttpOnly,
			SameSite: sameSiteToProto(c.SameSite),
		}
		switch {
		case c.Domain != "":
			p.Domain = c.Domain
		case pageURL != "":
			p.URL = pageURL
		default:
			continue
		}
		if !c.Expires.IsZero() {
			p.Expires = proto.TimeSinceEpoch(c.Expires.Unix())
		}
		out = append(out, p)
	}
	return out
}

// cookiesFromProto converts the page's cookie jar back to net/http cookies.
func cookiesFromProto(in []*proto.NetworkCookie) []*http.Cookie {
	out := make([]*http.Cookie, 0, len(in))
	for _, c := range in {
		hc := &http.Cookie{
			Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path,
			Secure: c.Secure, HttpOnly: c.HTTPOnly,
			SameSite: sameSiteFromProto(c.SameSite),
		}
		if !c.Session && c.Expires > 0 {
			hc.Expires = time.Unix(int64(c.Expires), 0).UTC()
		}
		out = append(out, hc)
	}
	return out
}

func sameSiteToProto(s http.SameSite) proto.NetworkCookieSameSite {
	switch s {
	case http.SameSiteStrictMode:
		return proto.NetworkCookieSameSiteStrict
	case http.SameSiteLaxMode:
		return proto.NetworkCookieSameSiteLax
	case http.SameSiteNoneMode:
		return proto.NetworkCookieSameSiteNone
	}
	return ""
}

func sameSiteFromProto(s proto.NetworkCookieSameSite) http.SameSite {
	switch s {
	case proto.NetworkCookieSameSiteStrict:
		return http.SameSiteStrictMode
	case proto.NetworkCookieSameSiteLax:
		return http.SameSiteLaxMode
	case proto.NetworkCookieSameSiteNone:
		return http.SameSiteNoneMode
	}
	return http.SameSiteDefaultMode
}
