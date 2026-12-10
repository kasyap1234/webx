// Package docs resolves a project's dependencies to documentation sources,
// builds versioned per-library doc packs (one SQLite index each), distributes
// them as prebuilt shards, and searches them offline.
package docs

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Ecosystems.
const (
	Go    = "go"
	NPM   = "npm"
	PyPI  = "pypi"
	Crate = "crates"
)

// Dep is one declared dependency of a project.
type Dep struct {
	Name      string `json:"name"`
	Version   string `json:"version"`            // "" = unpinned (resolve latest)
	Ecosystem string `json:"ecosystem"`          // go | npm | pypi | crates
	Exact     bool   `json:"exact"`              // Version is a locked/pinned release, not a range minimum
	Dev       bool   `json:"dev,omitempty"`      // dev/test/build-only dependency
	Indirect  bool   `json:"indirect,omitempty"` // transitive (go.mod // indirect)
	File      string `json:"file"`               // manifest the dep came from
}

// ResolveOptions tunes manifest scanning.
type ResolveOptions struct {
	Indirect bool // include go.mod `// indirect` requirements
	Dev      bool // include dev/test dependencies
}

// manifestParser reads one ecosystem's manifests from dir. A project with
// none of its files yields (nil, nil).
type manifestParser func(dir string) ([]Dep, error)

var manifestParsers = []manifestParser{parseGoMod, parsePackageJSON, parsePython, parseCargo}

// ResolveDir parses every supported manifest in dir and returns the
// dependencies, sorted by ecosystem then name and de-duplicated. A malformed
// manifest is reported alongside the deps that did parse.
func ResolveDir(dir string, opt ResolveOptions) ([]Dep, error) {
	var (
		out  []Dep
		errs []error
		seen = map[string]bool{}
	)
	for _, parse := range manifestParsers {
		deps, err := parse(dir)
		if err != nil {
			errs = append(errs, err)
		}
		for _, d := range deps {
			key := d.Ecosystem + "\x00" + d.Name
			if seen[key] || (d.Indirect && !opt.Indirect) || (d.Dev && !opt.Dev) {
				continue
			}
			seen[key] = true
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b Dep) int {
		if c := strings.Compare(a.Ecosystem, b.Ecosystem); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, errors.Join(errs...)
}

// readIfExists returns a file's contents, or ok=false when it is absent.
func readIfExists(dir, name string) (data []byte, ok bool, err error) {
	data, err = os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

var exactVerRe = regexp.MustCompile(`^v?\d+(\.\d+)*([-+.][0-9A-Za-z.+-]*)?$`)

// lowerBound picks the first comparator of spec that names a version the spec
// can resolve to: strict upper bounds ("<3") and exclusions ("!=1.0") name
// versions the spec rules out, so they are skipped. "" when none remains.
func lowerBound(spec string) string {
	var toks []string // comparators, with "">= 1.2" re-joined
	fields := strings.Fields(strings.NewReplacer(",", " ").Replace(spec))
	for n := 0; n < len(fields); n++ {
		f := fields[n]
		if f == "||" {
			break
		}
		if strings.Trim(f, "^~<>=! ") == "" && n+1 < len(fields) {
			n++
			f += fields[n]
		}
		toks = append(toks, f)
	}
	for _, t := range toks {
		if strings.HasPrefix(t, "!=") || strings.HasPrefix(t, "<") && !strings.HasPrefix(t, "<=") {
			continue
		}
		return t
	}
	return ""
}

// minVersion reduces a version requirement ("^1.2.3", ">=2.0,<3", "~=1.4",
// "==1.0") to its lowest concrete version. exact reports whether the spec
// pinned precisely that version. Specs with no usable version ("*", "latest",
// URLs, workspace refs) return "".
func minVersion(spec string) (ver string, exact bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.ContainsAny(spec, "/:@") && !strings.HasPrefix(spec, "=") {
		return "", false
	}
	pinned := strings.HasPrefix(spec, "==") || strings.HasPrefix(spec, "=") || exactVerRe.MatchString(spec)
	first := lowerBound(spec)
	ver = strings.TrimLeft(first, "^~<>=!v ")
	if ver == "" || ver[0] < '0' || ver[0] > '9' {
		return "", false
	}
	if i := strings.IndexAny(ver, " ;"); i >= 0 {
		ver = ver[:i]
	}
	return ver, pinned && !strings.ContainsAny(spec, "^~<>,*")
}
