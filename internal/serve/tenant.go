package serve

// tenant.go — per-tenant isolation for state that lives outside the job
// store: named browser sessions (cookie jars, live tabs) and the local
// page index behind max_age / change_tracking / pages-md.

import (
	"errors"
	"regexp"
	"sync"

	"github.com/kasyap1234/webx/web/index"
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

// indexSet lazily opens one page index per tenant. The deployment owner
// (env key) and unauthenticated single-tenant use share the default corpus
// the CLI populates; every other key gets its own file, so one tenant's
// snapshots can never answer another's max_age, change_tracking or
// /pages/md lookups.
type indexSet struct {
	mu      sync.Mutex
	entries map[string]*indexEntry
}

type indexEntry struct {
	once sync.Once
	idx  *index.Index
	err  error
}

func newIndexSet() *indexSet { return &indexSet{entries: map[string]*indexEntry{}} }

func indexPath(owner string) (string, bool) {
	switch owner {
	case "", envKeyID:
		return index.DefaultPathEnv(), true
	}
	if !sessionNameRe.MatchString(owner) {
		return "", false
	}
	return index.PathFor("t-" + owner), true
}

// For returns the tenant's index, or nil when it cannot be opened.
func (is *indexSet) For(owner string) *index.Index {
	path, ok := indexPath(owner)
	if !ok {
		return nil
	}
	is.mu.Lock()
	e := is.entries[path]
	if e == nil {
		e = &indexEntry{}
		is.entries[path] = e
	}
	is.mu.Unlock()
	e.once.Do(func() { e.idx, e.err = index.Open(path) })
	if e.err != nil {
		return nil
	}
	return e.idx
}

func (is *indexSet) Close() {
	is.mu.Lock()
	defer is.mu.Unlock()
	for _, e := range is.entries {
		if e.idx != nil {
			_ = e.idx.Close()
		}
	}
}
