package fetch

import "unicode/utf8"

// runeFloor returns the largest index <= n that does not fall inside a
// multi-byte rune, so s[:runeFloor(s, n)] is always valid UTF-8. Every
// byte-limit truncation in this package goes through it — slicing a string
// at a raw byte offset corrupts CJK/emoji text.
func runeFloor(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	return s[:runeFloor(s, n)]
}

// truncateStr is truncateUTF8 plus an ellipsis when something was cut.
func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return truncateUTF8(s, n) + "…"
}
