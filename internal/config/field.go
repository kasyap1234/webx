package config

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// field binds one environment key to its destination in Config. The schema
// is a list of fields, so the loader, the key registry, the `webx config`
// listing and the typo detector can never disagree.
type field struct {
	Key     string
	Alias   string // legacy/vendor fallback name, consulted when Key is unset
	Area    string
	Desc    string
	Default string // text parsed when the variable is unset ("" = zero value)
	Secret  bool

	set  func(raw string) error
	show func() string
}

func (f field) withAlias(a string) field { f.Alias = a; return f }
func (f field) secret() field            { f.Secret = true; return f }

// check validates one scalar; nil means acceptable.
type check func(string) error

func strField(dst *string, key, area, desc, def string, ck check) field {
	return field{
		Key: key, Area: area, Desc: desc, Default: def,
		set: func(raw string) error {
			if ck != nil {
				if err := ck(raw); err != nil {
					return err
				}
			}
			*dst = raw
			return nil
		},
		show: func() string { return *dst },
	}
}

func intField(dst *int, key, area, desc string, def, lo int) field {
	return field{
		Key: key, Area: area, Desc: desc, Default: strconv.Itoa(def),
		set: func(raw string) error {
			n, err := strconv.Atoi(raw)
			if err != nil {
				return fmt.Errorf("not an integer")
			}
			if n < lo {
				return fmt.Errorf("must be at least %d", lo)
			}
			*dst = n
			return nil
		},
		show: func() string { return strconv.Itoa(*dst) },
	}
}

// durField parses a Go duration. With bareSeconds, a plain integer means
// seconds (the historical WEBX_LLM_TIMEOUT form).
func durField(dst *time.Duration, key, area, desc, def string, bareSeconds bool) field {
	return field{
		Key: key, Area: area, Desc: desc, Default: def,
		set: func(raw string) error {
			d, err := parseDuration(raw, bareSeconds)
			if err != nil {
				return err
			}
			if d < 0 {
				return fmt.Errorf("must not be negative")
			}
			*dst = d
			return nil
		},
		show: func() string { return dst.String() },
	}
}

// retentionField is a duration where zero or negative both mean "keep
// forever" (WEBX_JOB_TTL has always accepted either).
func retentionField(dst *time.Duration, key, area, desc, def string) field {
	return field{
		Key: key, Area: area, Desc: desc, Default: def,
		set: func(raw string) error {
			d, err := parseDuration(raw, false)
			if err != nil {
				return err
			}
			*dst = d
			return nil
		},
		show: func() string { return dst.String() },
	}
}

func parseDuration(raw string, bareSeconds bool) (time.Duration, error) {
	if bareSeconds {
		if n, err := strconv.Atoi(raw); err == nil {
			return time.Duration(n) * time.Second, nil
		}
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("not a duration (e.g. 30s, 2m)")
	}
	return d, nil
}

func boolField(dst *bool, key, area, desc string, def bool) field {
	return field{
		Key: key, Area: area, Desc: desc, Default: strconv.FormatBool(def),
		set: func(raw string) error {
			switch strings.ToLower(raw) {
			case "1", "true", "yes", "on":
				*dst = true
			case "0", "false", "no", "off":
				*dst = false
			default:
				return fmt.Errorf("not a boolean (1/0, true/false, on/off)")
			}
			return nil
		},
		show: func() string { return strconv.FormatBool(*dst) },
	}
}

// listField parses a comma list; lower folds items to lower case.
func listField(dst *[]string, key, area, desc string, lower bool, ck check) field {
	return field{
		Key: key, Area: area, Desc: desc,
		set: func(raw string) error {
			var out []string
			for _, item := range strings.Split(raw, ",") {
				if item = strings.TrimSpace(item); lower {
					item = strings.ToLower(item)
				}
				if item == "" {
					continue
				}
				if ck != nil {
					if err := ck(item); err != nil {
						return fmt.Errorf("%q: %w", item, err)
					}
				}
				out = append(out, item)
			}
			*dst = out
			return nil
		},
		show: func() string { return strings.Join(*dst, ",") },
	}
}

// ── validators ──────────────────────────────────────────────────────────

func oneOf(allowed ...string) check {
	return func(s string) error {
		if !slices.Contains(allowed, s) {
			return fmt.Errorf("unknown value (want %s)", strings.Join(allowed, "|"))
		}
		return nil
	}
}

func urlWith(schemes ...string) check {
	return func(s string) error {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return fmt.Errorf("not a valid URL")
		}
		if !slices.Contains(schemes, u.Scheme) {
			return fmt.Errorf("scheme must be %s", strings.Join(schemes, "|"))
		}
		return nil
	}
}

func addrOrCIDR(s string) error {
	if _, err := netip.ParsePrefix(s); err == nil {
		return nil
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return nil
	}
	return fmt.Errorf("not an IP address or CIDR")
}

func hostOrHostPort(s string) error {
	if strings.ContainsAny(s, "/ ") {
		return fmt.Errorf("want host or host:port")
	}
	if strings.Contains(s, ":") {
		if _, _, err := net.SplitHostPort(s); err != nil {
			return fmt.Errorf("want host or host:port")
		}
	}
	return nil
}

func domain(s string) error {
	if strings.ContainsAny(s, "/: ") {
		return fmt.Errorf("want a bare domain, e.g. example.com")
	}
	return nil
}

func ed25519PubKey(s string) error {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != 32 {
		return fmt.Errorf("want a base64 Ed25519 public key (32 bytes)")
	}
	return nil
}

// tierMap checks "id:tier[:days],..." — the shape fulfill.ParseProductMap
// reads. Malformed entries there are silently skipped, which on a payments
// path means a customer who paid gets nothing.
func tierMap(s string) error {
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		f := strings.Split(part, ":")
		if len(f) < 2 || len(f) > 3 || f[0] == "" || f[1] == "" {
			return fmt.Errorf("entry %q: want id:tier[:days]", part)
		}
		if len(f) == 3 {
			if n, err := strconv.Atoi(f[2]); err != nil || n < 0 {
				return fmt.Errorf("entry %q: days must be a non-negative integer", part)
			}
		}
	}
	return nil
}
