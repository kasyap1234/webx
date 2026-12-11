package docs

import (
	"fmt"
	"strings"
)

// parseCargo reads Cargo.toml dependency tables and pins versions from
// Cargo.lock (the highest locked version when a crate appears more than once).
func parseCargo(dir string) ([]Dep, error) {
	data, ok, err := readIfExists(dir, "Cargo.toml")
	if !ok {
		return nil, err
	}
	t, err := parseTOML(string(data))
	if err != nil {
		return nil, fmt.Errorf("Cargo.toml: %w", err)
	}
	locked := cargoLocked(dir)

	var deps []Dep
	add := func(tbl tomlTable, dev bool) {
		for name, v := range tbl {
			spec := ""
			switch x := v.(type) {
			case string:
				spec = x
			case tomlTable:
				if _, local := x["path"]; local {
					continue
				}
				if _, vcs := x["git"]; vcs {
					continue
				}
				spec, _ = x["version"].(string)
				if pkg, _ := x["package"].(string); pkg != "" {
					name = pkg // renamed dependency: docs live under the real crate
				}
			}
			d := Dep{Name: name, Ecosystem: Crate, Dev: dev, File: "Cargo.toml"}
			d.Version, d.Exact = minVersion(spec)
			d.Exact = d.Exact && strings.HasPrefix(spec, "=") // a bare Cargo version is a caret range
			if lv := locked[name]; lv != "" {
				d.Version, d.Exact = lv, true
			}
			deps = append(deps, d)
		}
	}
	scan := func(t tomlTable) {
		add(tomlTableAt(t, "dependencies"), false)
		add(tomlTableAt(t, "build-dependencies"), true)
		add(tomlTableAt(t, "dev-dependencies"), true)
	}
	scan(t)
	add(tomlTableAt(t, "workspace", "dependencies"), false)
	for _, target := range tomlTableAt(t, "target") {
		if tt, ok := target.(tomlTable); ok {
			scan(tt)
		}
	}
	return deps, nil
}

func cargoLocked(dir string) map[string]string {
	out := map[string]string{}
	data, ok, _ := readIfExists(dir, "Cargo.lock")
	if !ok {
		return out
	}
	t, err := parseTOML(string(data))
	if err != nil {
		return out
	}
	pkgs, _ := t["package"].([]any)
	for _, p := range pkgs {
		pt, ok := p.(tomlTable)
		if !ok {
			continue
		}
		n, _ := pt["name"].(string)
		v, _ := pt["version"].(string)
		if n != "" && v != "" && (out[n] == "" || cmpVersion(v, out[n]) > 0) {
			out[n] = v
		}
	}
	return out
}
