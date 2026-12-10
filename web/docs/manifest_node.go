package docs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// parsePackageJSON reads package.json and pins each dependency from the
// first lockfile that knows it: package-lock.json, pnpm-lock.yaml, yarn.lock.
func parsePackageJSON(dir string) ([]Dep, error) {
	data, ok, err := readIfExists(dir, "package.json")
	if !ok {
		return nil, err
	}
	var pkg struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, fmt.Errorf("package.json: %w", err)
	}
	lock := loadJSLock(dir)

	var deps []Dep
	add := func(m map[string]string, dev bool) {
		for name, spec := range m {
			if isLocalSpec(spec) {
				continue
			}
			d := Dep{Name: name, Ecosystem: NPM, Dev: dev, File: "package.json"}
			d.Version, d.Exact = minVersion(spec)
			if v := lock(name, spec); v != "" {
				d.Version, d.Exact = v, true
			}
			deps = append(deps, d)
		}
	}
	add(pkg.Dependencies, false)
	add(pkg.OptionalDependencies, false)
	add(pkg.DevDependencies, true)
	return deps, nil
}

// isLocalSpec reports specs that point at the workspace or a VCS/tarball
// rather than a registry release — nothing for a docs pack to follow.
func isLocalSpec(spec string) bool {
	for _, p := range []string{"workspace:", "file:", "link:", "git", "http", "github:", "portal:", "patch:"} {
		if strings.HasPrefix(spec, p) {
			return true
		}
	}
	return false
}

// jsLock resolves (name, declared spec) to a locked version, "" if unknown.
type jsLock func(name, spec string) string

func loadJSLock(dir string) jsLock {
	if data, ok, _ := readIfExists(dir, "package-lock.json"); ok {
		if l := npmLock(data); l != nil {
			return l
		}
	}
	if data, ok, _ := readIfExists(dir, "pnpm-lock.yaml"); ok {
		if l := pnpmLock(data); l != nil {
			return l
		}
	}
	if data, ok, _ := readIfExists(dir, "yarn.lock"); ok {
		return yarnLock(data)
	}
	return func(string, string) string { return "" }
}

// npmLock handles lockfileVersion 1 ("dependencies") and 2/3 ("packages").
func npmLock(data []byte) jsLock {
	var lf struct {
		Packages     map[string]struct{ Version string } `json:"packages"`
		Dependencies map[string]struct{ Version string } `json:"dependencies"`
	}
	if json.Unmarshal(data, &lf) != nil {
		return nil
	}
	return func(name, _ string) string {
		if p, ok := lf.Packages["node_modules/"+name]; ok {
			return p.Version
		}
		return lf.Dependencies[name].Version
	}
}

// pnpmLock reads the root importer (v6+/v9) or the top-level sections (v5).
func pnpmLock(data []byte) jsLock {
	var lf struct {
		Importers map[string]pnpmSections `yaml:"importers"`
		Top       pnpmSections            `yaml:",inline"`
	}
	if yaml.Unmarshal(data, &lf) != nil {
		return nil
	}
	root := lf.Top
	if imp, ok := lf.Importers["."]; ok {
		root = imp
	}
	return func(name, _ string) string {
		for _, sec := range []map[string]any{root.Dependencies, root.DevDependencies, root.OptionalDependencies} {
			if v := pnpmVersion(sec[name]); v != "" {
				return v
			}
		}
		return ""
	}
}

type pnpmSections struct {
	Dependencies         map[string]any `yaml:"dependencies"`
	DevDependencies      map[string]any `yaml:"devDependencies"`
	OptionalDependencies map[string]any `yaml:"optionalDependencies"`
}

// pnpmVersion extracts "1.2.3" from `1.2.3(peer@x)`, `1.2.3_peer`, or
// `{specifier, version}`.
func pnpmVersion(v any) string {
	if m, ok := v.(map[string]any); ok {
		v = m["version"]
	}
	s, _ := v.(string)
	if i := strings.IndexAny(s, "(_"); i >= 0 {
		s = s[:i]
	}
	if isLocalSpec(s) || strings.HasPrefix(s, "/") {
		return ""
	}
	return s
}

// yarnLock reads classic (v1) and berry lockfiles. Entries look like
//
//	"name@^1.0.0", name@~1.1:
//	  version "1.2.3"        (v1)   |   version: 1.2.3   (berry)
//
// Lookup prefers the entry matching the declared spec, else any version of
// the package.
func yarnLock(data []byte) jsLock {
	bySpec := map[string]string{} // "name@spec" -> version
	byName := map[string]string{} // name -> last version seen
	var keys []string
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "" || line[0] == '#':
		case line[0] != ' ':
			keys = keys[:0]
			for _, k := range strings.Split(strings.TrimSuffix(strings.TrimSpace(line), ":"), ",") {
				keys = append(keys, strings.Trim(strings.TrimSpace(k), `"`))
			}
		default:
			f := strings.TrimSpace(line)
			if !strings.HasPrefix(f, "version") {
				continue
			}
			v := strings.Trim(strings.TrimLeft(strings.TrimPrefix(f, "version"), ": "), `"`)
			for _, k := range keys {
				bySpec[k] = v
				if at := strings.LastIndex(k, "@"); at > 0 {
					byName[k[:at]] = v
				}
			}
		}
	}
	return func(name, spec string) string {
		if v := bySpec[name+"@"+spec]; v != "" {
			return v
		}
		if v := bySpec[name+"@npm:"+spec]; v != "" {
			return v
		}
		return byName[name]
	}
}
