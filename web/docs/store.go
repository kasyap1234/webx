package docs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Manifest describes one built pack. It is stored beside the pack file and
// embedded in the remote index.json.
type Manifest struct {
	Lib        string    `json:"lib"`
	Version    string    `json:"version"`
	Ecosystem  string    `json:"ecosystem"`
	Sources    []string  `json:"sources"`
	BuiltAt    time.Time `json:"built_at"`
	Pages      int       `json:"pages"`
	Embedded   bool      `json:"embedded"` // chunk vectors present
	EmbedModel string    `json:"embed_model,omitempty"`
	Bytes      int64     `json:"bytes"`
	SHA256     string    `json:"sha256"`
}

// Spec is a parsed `[eco:]lib[@version]` argument.
type Spec struct{ Ecosystem, Lib, Version string }

func (s Spec) String() string {
	out := s.Lib
	if s.Ecosystem != "" {
		out = s.Ecosystem + ":" + out
	}
	if s.Version != "" {
		out += "@" + s.Version
	}
	return out
}

var ecosystems = []string{Go, NPM, PyPI, Crate}

// ParseSpec parses "eco:lib@version". The ecosystem is inferred when the
// lib's shape makes it unambiguous (a dotted module path is Go, an @scope/
// name is npm); otherwise it stays empty for the caller to resolve.
func ParseSpec(arg string) (Spec, error) {
	var s Spec
	if eco, rest, ok := strings.Cut(arg, ":"); ok && slices.Contains(ecosystems, eco) {
		s.Ecosystem, arg = eco, rest
	}
	// A leading "@" is an npm scope, not a version separator.
	if i := strings.LastIndex(arg, "@"); i > 0 {
		s.Lib, s.Version = arg[:i], strings.TrimSpace(arg[i+1:])
	} else {
		s.Lib = arg
	}
	if s.Lib == "" {
		return s, fmt.Errorf("invalid library spec %q", arg)
	}
	if s.Ecosystem == "" {
		switch first, _, _ := strings.Cut(s.Lib, "/"); {
		case strings.HasPrefix(s.Lib, "@"):
			s.Ecosystem = NPM
		case strings.Contains(first, "."):
			s.Ecosystem = Go
		}
	}
	return s, nil
}

// Store is the on-disk collection of packs:
// <Dir>/<eco>/<lib>/<version>.db plus <version>.json.
type Store struct{ Dir string }

// DefaultDir is Settings.Dir, else ~/.webx/docs.
func DefaultDir() string {
	if d := current().Dir; d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "webx-docs"
	}
	return filepath.Join(home, ".webx", "docs")
}

// CacheDir is where registry lookups and the remote index are cached.
func (s Store) CacheDir() string { return filepath.Join(s.Dir, ".cache") }

var (
	// pathSafe is the plain flattening, used when it is unambiguous.
	pathSafe = strings.NewReplacer("/", "__", `\`, "%5C", ":", "%3A")
	// pathEscaped additionally escapes "_" and "%" so a literal underscore
	// can never be mistaken for a flattened separator.
	pathEscaped = strings.NewReplacer("%", "%25", "_", "%5F", "/", "__", `\`, "%5C", ":", "%3A")
	// pathAmbiguous matches names where "_" could collide with the "__" that
	// stands for "/": literal "__", underscores touching a separator, or a
	// literal "%" (which the escape forms below use).
	pathAmbiguous = regexp.MustCompile(`__|%|_[/\\]|[/\\]_`)
)

// safeName flattens a lib name into one path element ("@types/node" ->
// "@types__node"). It is injective: names that the plain flattening would
// confuse (a/b vs a__b) take an escaped form that no plain name can produce.
// ".." can never survive because "/" is gone and a dot-prefixed name is
// rejected by validate.
func safeName(lib string) string {
	if pathAmbiguous.MatchString(lib) {
		return pathEscaped.Replace(lib)
	}
	return pathSafe.Replace(lib)
}

func (s Store) base(eco, lib, ver string) string {
	return filepath.Join(s.Dir, eco, safeName(lib), safeName(ver))
}

// DBPath is the pack's SQLite file.
func (s Store) DBPath(eco, lib, ver string) string { return s.base(eco, lib, ver) + ".db" }

func (s Store) manifestPath(eco, lib, ver string) string { return s.base(eco, lib, ver) + ".json" }

func validate(eco, lib, ver string) error {
	if !slices.Contains(ecosystems, eco) {
		return fmt.Errorf("unknown ecosystem %q", eco)
	}
	for _, p := range []string{lib, ver} {
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "..") || strings.ContainsRune(p, 0) {
			return fmt.Errorf("invalid pack name %q", p)
		}
	}
	return nil
}

// Has reports whether an installed pack exists for the exact version.
func (s Store) Has(eco, lib, ver string) bool {
	_, err := os.Stat(s.DBPath(eco, lib, ver))
	return err == nil
}

// List returns every installed pack, sorted by ecosystem, lib, version
// (newest first within a lib).
func (s Store) List() ([]Manifest, error) {
	var out []Manifest
	for _, eco := range ecosystems {
		files, err := filepath.Glob(filepath.Join(s.Dir, eco, "*", "*.json"))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			var m Manifest
			if json.Unmarshal(b, &m) == nil && m.Lib != "" && s.Has(m.Ecosystem, m.Lib, m.Version) {
				out = append(out, m)
			}
		}
	}
	slices.SortFunc(out, func(a, b Manifest) int {
		if c := strings.Compare(a.Ecosystem+a.Lib, b.Ecosystem+b.Lib); c != 0 {
			return c
		}
		return cmpVersion(b.Version, a.Version)
	})
	return out, nil
}

// Remove deletes the matching packs (all versions when spec.Version is
// empty) and returns how many were removed.
func (s Store) Remove(spec Spec) (int, error) {
	all, err := s.List()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, m := range all {
		if !spec.matches(m) {
			continue
		}
		if err := validate(m.Ecosystem, m.Lib, m.Version); err != nil {
			return n, err
		}
		for _, p := range []string{s.DBPath(m.Ecosystem, m.Lib, m.Version), s.manifestPath(m.Ecosystem, m.Lib, m.Version)} {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return n, err
			}
		}
		n++
	}
	return n, nil
}

// matches reports whether an installed pack satisfies the spec: same lib
// (and ecosystem when given), and a version equal to or refining the spec's.
func (sp Spec) matches(m Manifest) bool {
	return (sp.Ecosystem == "" || sp.Ecosystem == m.Ecosystem) &&
		sp.Lib == m.Lib && (sp.Version == "" || hasVersionPrefix(m.Version, sp.Version))
}

// install moves a finished pack file into place and writes its manifest,
// manifest last so List never reports a pack whose file is incomplete.
func (s Store) install(tmpDB string, m Manifest) error {
	if err := validate(m.Ecosystem, m.Lib, m.Version); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.DBPath(m.Ecosystem, m.Lib, m.Version)), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmpDB, s.DBPath(m.Ecosystem, m.Lib, m.Version)); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.manifestPath(m.Ecosystem, m.Lib, m.Version), b)
}

// fileSHA256 streams a file through SHA-256.
func fileSHA256(path string) (sum string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), size, err
}
