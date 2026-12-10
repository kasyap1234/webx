package netguard

import (
	"net/netip"
	"strconv"
	"strings"
)

// parseLegacyIPv4 parses the inet_aton forms that net/netip rejects but
// libc resolvers, curl and browsers accept: "2130706433" (single decimal),
// "127.1" (short), "0177.0.0.1" (octal) and "0x7f.1" (hex). A URL host in
// one of these forms is a literal address, never a DNS name, so it must be
// vetted as an IP.
func parseLegacyIPv4(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var nums [4]uint64
	for i, p := range parts {
		n, ok := parseIPv4Part(p)
		if !ok {
			return netip.Addr{}, false
		}
		nums[i] = n
	}
	// The last part fills all remaining bytes; earlier parts are one byte.
	last := len(parts) - 1
	if nums[last] >= uint64(1)<<(8*uint(4-last)) {
		return netip.Addr{}, false
	}
	var v uint64
	for i := 0; i < last; i++ {
		if nums[i] > 255 {
			return netip.Addr{}, false
		}
		v |= nums[i] << (8 * uint(3-i))
	}
	v |= nums[last]
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), true
}

func parseIPv4Part(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	base := 10
	switch {
	case strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X"):
		base, s = 16, s[2:]
		if s == "" {
			return 0, true
		}
	case len(s) > 1 && s[0] == '0':
		base, s = 8, s[1:]
	}
	n, err := strconv.ParseUint(s, base, 32)
	return n, err == nil
}
