package docs

import (
	"strconv"
	"strings"
)

// versionParts returns the numeric dotted components of v ("v1.12.3-rc1" ->
// [1 12 3]); the prerelease/build suffix is ignored.
func versionParts(v string) []int {
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var out []int
	for p := range strings.SplitSeq(v, ".") {
		n, err := strconv.Atoi(p)
		if err != nil {
			break
		}
		out = append(out, n)
	}
	return out
}

// cmpVersion orders two versions numerically; a release sorts above its own
// prerelease ("1.0.0" > "1.0.0-rc1").
func cmpVersion(a, b string) int {
	pa, pb := versionParts(a), versionParts(b)
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			return x - y
		}
	}
	switch pre, pre2 := strings.Contains(a, "-"), strings.Contains(b, "-"); {
	case pre && !pre2:
		return -1
	case !pre && pre2:
		return 1
	}
	return strings.Compare(a, b)
}

// hasVersionPrefix reports whether v is the version prefix or a refinement
// of it on a component boundary: "19" matches "19.2.1", not "190.0.0".
func hasVersionPrefix(v, prefix string) bool {
	v, prefix = strings.TrimPrefix(v, "v"), strings.TrimPrefix(prefix, "v")
	return v == prefix || strings.HasPrefix(v, prefix+".")
}

// majorMinor returns "M.m" ("M" when v has no minor).
func majorMinor(v string) (major, minor string) {
	p := versionParts(v)
	switch {
	case len(p) == 0:
		return "", ""
	case len(p) == 1:
		return strconv.Itoa(p[0]), "0"
	}
	return strconv.Itoa(p[0]), strconv.Itoa(p[1])
}
