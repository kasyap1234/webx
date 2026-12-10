// Package netguard is webx's outbound-target policy: the one place that
// decides whether a fetch may reach a host. A public webxd must not become
// an internal-network proxy, and a URL check alone cannot guarantee that —
// DNS can answer differently between check and dial (rebinding) and a
// redirect can point anywhere. So the policy is enforced at three layers:
//
//   - CheckURL vets a URL up front (scheme, domain lists, resolved IPs) and
//     fails closed when DNS fails.
//   - Control, installed on net.Dialer, re-checks the address actually being
//     connected to, after resolution — the only check rebinding cannot beat.
//   - CheckRedirect re-vets every redirect hop.
//
// A nil *Policy means "no guard" and every method is a no-op, so callers
// (the CLI by default) can pass it through unconditionally.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/idna"
)

// ErrBlocked is wrapped by every refusal so callers can errors.Is it.
var ErrBlocked = errors.New("target not allowed")

// maxRedirects mirrors net/http's default redirect cap.
const maxRedirects = 10

// Resolver is the DNS lookup seam; *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// DefaultResolver answers lookups for policies that set no Resolver. It is
// a process-wide seam, assigned only at program or test init.
var DefaultResolver Resolver = net.DefaultResolver

// Policy decides whether an outbound request may proceed.
type Policy struct {
	BlockPrivate bool     // refuse private/loopback/link-local/metadata/reserved targets
	Allow        []string // when non-empty, only these domains (and subdomains) pass
	Deny         []string // these domains (and subdomains) are refused
	Resolver     Resolver // nil → DefaultResolver
	// AllowNAT64 lets addresses in the NAT64 well-known prefix through when
	// the IPv4 address they embed is itself allowed. Off by default: NAT64
	// can smuggle an internal IPv4 destination past a naive check. Enable for
	// IPv6-only hosts that reach IPv4 sites through a translator.
	AllowNAT64 bool
}

// SplitCSV splits a comma list into trimmed, lowercased, non-empty items.
func SplitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// CheckURL vets rawURL: http(s) only, domain allow/deny lists, and — when
// BlockPrivate is set — every address the host resolves to. A DNS failure
// refuses the URL: failing open would let an attacker pick a name whose
// lookup errors here but succeeds at dial time.
func (p *Policy) CheckURL(ctx context.Context, rawURL string) error {
	if p == nil {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("%w: bad url", ErrBlocked)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%w: scheme %q", ErrBlocked, u.Scheme)
	}
	host, err := normalizeHost(u.Hostname())
	if err != nil {
		return fmt.Errorf("%w: host %q: %v", ErrBlocked, u.Hostname(), err)
	}
	if len(p.Allow) > 0 && !domainMatch(host, p.Allow) {
		return fmt.Errorf("%w: domain %s not in allow list", ErrBlocked, host)
	}
	if domainMatch(host, p.Deny) {
		return fmt.Errorf("%w: domain %s is denied", ErrBlocked, host)
	}
	if !p.BlockPrivate {
		return nil
	}
	return p.checkHost(ctx, host)
}

// checkHost vets a hostname or literal address against the address policy.
func (p *Policy) checkHost(ctx context.Context, host string) error {
	if ip, ok := literalAddr(host); ok {
		return p.checkAddr(ip)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("%w: %s is loopback", ErrBlocked, host)
	}
	ips, err := p.resolver().LookupNetIP(ctx, "ip", host)
	if err != nil {
		return fmt.Errorf("%w: resolve %s: %v", ErrBlocked, host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("%w: %s did not resolve", ErrBlocked, host)
	}
	// ANY private answer refuses: a "one good, one bad" record set must not
	// leave the choice to the dialer's happy-eyeballs.
	for _, ip := range ips {
		if err := p.checkAddr(ip); err != nil {
			return fmt.Errorf("%s resolves to %w", host, err)
		}
	}
	return nil
}

func (p *Policy) resolver() Resolver {
	if p.Resolver != nil {
		return p.Resolver
	}
	return DefaultResolver
}

// literalAddr parses host as an IP literal, including the legacy
// decimal/octal/hex IPv4 spellings that libc resolvers accept.
func literalAddr(host string) (netip.Addr, bool) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip, true
	}
	return parseLegacyIPv4(host)
}

// nat64WellKnown is the RFC 6052 prefix AllowNAT64 can unblock.
var nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")

func (p *Policy) checkAddr(ip netip.Addr) error {
	if p != nil && p.AllowNAT64 {
		if v4, ok := embeddedNAT64(ip); ok {
			ip = v4
		}
	}
	if IsBlockedAddr(ip) {
		return fmt.Errorf("%w: private/internal address %s", ErrBlocked, ip.Unmap())
	}
	return nil
}

// Control is a net.Dialer.Control hook. The dialer calls it after DNS
// resolution with the exact "ip:port" it is about to connect to, so a name
// that resolved public at CheckURL time and private at dial time (DNS
// rebinding) is still refused.
func (p *Policy) Control(network, address string, _ syscall.RawConn) error {
	if p == nil || !p.BlockPrivate {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: bad dial address %q", ErrBlocked, address)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: dial address %q is not an IP", ErrBlocked, address)
	}
	return p.checkAddr(ip)
}

// Dialer returns a net.Dialer that enforces the policy on every connection.
// With a nil policy it is a plain dialer.
func (p *Policy) Dialer(timeout time.Duration) *net.Dialer {
	d := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	if p != nil {
		d.Control = p.Control
	}
	return d
}

// CheckRedirect is an http.Client.CheckRedirect that caps hops and
// re-vets each Location — a public page 302ing to 169.254.169.254 is the
// textbook SSRF bypass.
func (p *Policy) CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return p.CheckURL(req.Context(), req.URL.String())
}

// embeddedNAT64 extracts the IPv4 address from a 64:ff9b::/96 address. The
// local-use 64:ff9b:1::/48 prefix has no fixed embedding here and stays
// blocked.
func embeddedNAT64(ip netip.Addr) (netip.Addr, bool) {
	ip = ip.Unmap().WithZone("")
	if !ip.Is6() || !nat64WellKnown.Contains(ip) {
		return netip.Addr{}, false
	}
	b := ip.As16()
	return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
}

// normalizeHost converts a URL hostname to its canonical ASCII form so that
// allow/deny matching, literal-IP parsing and DNS all see the same name: a
// full-width, ideographic-dot or zero-width-padded spelling must not slip
// past a list entry the resolver would still map to the same host. IPv6
// literals pass through; any conversion failure is an error (refuse).
func normalizeHost(h string) (string, error) {
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return "", errors.New("empty host")
	}
	if strings.Contains(h, ":") {
		ip, err := netip.ParseAddr(h)
		if err != nil {
			return "", err
		}
		return ip.String(), nil
	}
	a, err := idna.Lookup.ToASCII(h)
	if err != nil {
		return "", err
	}
	a = strings.TrimSuffix(strings.ToLower(a), ".")
	if a == "" {
		return "", errors.New("empty host")
	}
	return a, nil
}

func domainMatch(host string, list []string) bool {
	for _, d := range list {
		if n, err := normalizeHost(d); err == nil {
			d = n
		}
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}
