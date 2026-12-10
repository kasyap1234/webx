package serve

// tenant.go — per-tenant isolation for state that lives outside the job
// store: named browser sessions (cookie jars, live tabs). The per-tenant
// page index lives in index_set.go.

import (
	"errors"
	"regexp"
)

// sessionNameRe is the only shape a caller-supplied session name may take.
// Names end up in file paths (cookie jars) and map keys, so anything that
// could traverse or collide is refused up front.
var sessionNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

var errBadSessionName = errors.New("session names must match [A-Za-z0-9_-]{1,64}")

func validSessionName(name string) error {
	if name != "" && !sessionNameRe.MatchString(name) {
		return errBadSessionName
	}
	return nil
}

// scopedSession namespaces a session name by its owner: tenant A's "login"
// and tenant B's "login" are different jars and different tabs. Owner ids
// are hex (or "env"), never containing '_', so the join is unambiguous.
func scopedSession(owner, name string) string {
	if name == "" {
		return ""
	}
	if owner == "" {
		owner = anonKey
	}
	return owner + "_" + name
}
