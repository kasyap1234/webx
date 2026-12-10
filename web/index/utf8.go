package index

import "unicode/utf8"

// TruncateUTF8 cuts s to at most maxBytes without splitting a multi-byte
// rune: the cut backs up to the nearest rune boundary. It never allocates.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	// A UTF-8 rune is at most 4 bytes, so at most 3 steps back.
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// TruncateEllipsis is TruncateUTF8 plus a trailing "…" when it cut anything.
func TruncateEllipsis(s string, maxBytes int) string {
	t := TruncateUTF8(s, maxBytes)
	if len(t) < len(s) {
		return t + "…"
	}
	return t
}
