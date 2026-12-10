package docs

import (
	"fmt"
	"regexp"
	"strings"
)

// parsePython reads pyproject.toml (PEP 621, dependency groups, Poetry) and
// requirements.txt, pinning versions from uv.lock / poetry.lock when present.
func parsePython(dir string) ([]Dep, error) {
	var (
		deps []Dep
		errs []error
	)
	if data, ok, err := readIfExists(dir, "pyproject.toml"); ok {
		d, perr := pyprojectDeps(string(data))
		deps, errs = append(deps, d...), append(errs, perr)
	} else if err != nil {
		errs = append(errs, err)
	}
	if data, ok, err := readIfExists(dir, "requirements.txt"); ok {
		deps = append(deps, requirementsDeps(string(data), "requirements.txt", false)...)
	} else if err != nil {
		errs = append(errs, err)
	}
	if len(deps) > 0 {
		locked := pyLocked(dir)
		for i, d := range deps {
			if v := locked[normPyName(d.Name)]; v != "" {
				deps[i].Version, deps[i].Exact = v, true
			}
		}
	}
	return deps, joinNonNil(errs)
}

func joinNonNil(errs []error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

var pyNameRe = regexp.MustCompile(`[-_.]+`)

// normPyName is the PEP 503 canonical project name.
func normPyName(s string) string { return strings.ToLower(pyNameRe.ReplaceAllString(s, "-")) }

// pyReq parses a PEP 508 requirement ("httpx[http2]>=0.27; python_version>'3.8'").
// ok=false for URL / local-path requirements.
func pyReq(line string) (name, spec string, ok bool) {
	line, _, _ = strings.Cut(line, ";")
	line = strings.TrimSpace(line)
	end := strings.IndexAny(line, "[<>=!~ @(")
	if end < 0 {
		end = len(line)
	}
	name = line[:end]
	rest := strings.TrimSpace(line[end:])
	if name == "" || strings.HasPrefix(rest, "@") || strings.ContainsAny(name, "/\\:") {
		return "", "", false
	}
	if strings.HasPrefix(rest, "[") { // extras
		if i := strings.Index(rest, "]"); i >= 0 {
			rest = strings.TrimSpace(rest[i+1:])
		}
	}
	return name, strings.Trim(rest, "() "), true
}

func pyDep(name, spec, file string, dev bool) Dep {
	d := Dep{Name: name, Ecosystem: PyPI, Dev: dev, File: file}
	d.Version, d.Exact = minVersion(spec)
	return d
}

func requirementsDeps(src, file string, dev bool) []Dep {
	var deps []Dep
	for line := range strings.Lines(src) {
		if i := strings.Index(line, " #"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == '-' {
			continue
		}
		if name, spec, ok := pyReq(line); ok {
			deps = append(deps, pyDep(name, spec, file, dev))
		}
	}
	return deps
}

func pyprojectDeps(src string) ([]Dep, error) {
	t, err := parseTOML(src)
	if err != nil {
		return nil, fmt.Errorf("pyproject.toml: %w", err)
	}
	const file = "pyproject.toml"
	var deps []Dep
	addList := func(v any, dev bool) {
		for _, req := range tomlStrings(v) {
			if name, spec, ok := pyReq(req); ok {
				deps = append(deps, pyDep(name, spec, file, dev))
			}
		}
	}
	if v, ok := tomlGet(t, "project", "dependencies"); ok {
		addList(v, false)
	}
	for _, key := range [][]string{{"project", "optional-dependencies"}, {"dependency-groups"}} {
		for group, v := range tomlTableAt(t, key...) {
			addList(v, group == "dev" || group == "test" || group == "lint" || group == "docs" || key[0] == "dependency-groups")
		}
	}
	addPoetry := func(tbl tomlTable, dev bool) {
		for name, v := range tbl {
			if strings.EqualFold(name, "python") {
				continue
			}
			spec := ""
			switch x := v.(type) {
			case string:
				spec = x
			case tomlTable:
				spec, _ = x["version"].(string)
				if _, local := x["path"]; local {
					continue
				}
				if _, vcs := x["git"]; vcs {
					continue
				}
			}
			deps = append(deps, pyDep(name, spec, file, dev))
		}
	}
	addPoetry(tomlTableAt(t, "tool", "poetry", "dependencies"), false)
	addPoetry(tomlTableAt(t, "tool", "poetry", "dev-dependencies"), true)
	for _, g := range tomlTableAt(t, "tool", "poetry", "group") {
		if gt, ok := g.(tomlTable); ok {
			addPoetry(tomlTableAt(gt, "dependencies"), true)
		}
	}
	return deps, nil
}

// pyLocked maps normalized names to versions from uv.lock or poetry.lock —
// both are `[[package]] name = … version = …` arrays of tables.
func pyLocked(dir string) map[string]string {
	out := map[string]string{}
	for _, name := range []string{"uv.lock", "poetry.lock"} {
		data, ok, _ := readIfExists(dir, name)
		if !ok {
			continue
		}
		t, err := parseTOML(string(data))
		if err != nil {
			continue
		}
		pkgs, _ := t["package"].([]any)
		for _, p := range pkgs {
			if pt, ok := p.(tomlTable); ok {
				n, _ := pt["name"].(string)
				v, _ := pt["version"].(string)
				if n != "" && v != "" {
					out[normPyName(n)] = v
				}
			}
		}
		return out
	}
	return out
}
