package docs

import "fmt"

// Complete fills in whatever a bare `lib[@version]` spec leaves open, using
// the project's resolved dependencies and the curated override table: the
// ecosystem when ambiguous, and the version from the lockfile. It returns an
// error when the ecosystem cannot be determined unambiguously.
func (s Spec) Complete(deps []Dep) (Spec, error) {
	var matches []Dep
	for _, d := range deps {
		if d.Name == s.Lib && (s.Ecosystem == "" || d.Ecosystem == s.Ecosystem) {
			matches = append(matches, d)
		}
	}
	if s.Ecosystem == "" {
		switch {
		case len(matches) == 1:
			s.Ecosystem = matches[0].Ecosystem
		case len(matches) > 1:
			return s, fmt.Errorf("%q exists in several ecosystems of this project; write eco:%s", s.Lib, s.Lib)
		default:
			var known []string
			for _, eco := range ecosystems {
				if HasOverride(eco, s.Lib) {
					known = append(known, eco)
				}
			}
			if len(known) != 1 {
				return s, fmt.Errorf("can't tell which ecosystem %q belongs to; write go:, npm:, pypi: or crates: before it", s.Lib)
			}
			s.Ecosystem = known[0]
		}
	}
	if s.Version == "" {
		for _, d := range matches {
			if d.Ecosystem == s.Ecosystem {
				s.Version = d.Version
			}
		}
	}
	return s, nil
}
