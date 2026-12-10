package docs

import (
	"strings"
)

// parseGoMod reads require directives (single-line and block form) from
// go.mod. Go versions are always exact: MVS has already pinned them.
func parseGoMod(dir string) ([]Dep, error) {
	data, ok, err := readIfExists(dir, "go.mod")
	if !ok {
		return nil, err
	}
	var (
		deps    []Dep
		inBlock bool
	)
	for line := range strings.Lines(string(data)) {
		code, comment, _ := strings.Cut(line, "//")
		fields := strings.Fields(code)
		switch {
		case len(fields) == 0:
			continue
		case inBlock && fields[0] == ")":
			inBlock = false
			continue
		case !inBlock && len(fields) >= 2 && fields[0] == "require" && fields[1] == "(":
			inBlock = true
			continue
		case !inBlock && len(fields) >= 3 && fields[0] == "require":
			fields = fields[1:]
		case !inBlock:
			continue
		}
		if len(fields) < 2 {
			continue
		}
		deps = append(deps, Dep{
			Name: fields[0], Version: fields[1], Ecosystem: Go, Exact: true,
			Indirect: strings.Contains(comment, "indirect"), File: "go.mod",
		})
	}
	return deps, nil
}
