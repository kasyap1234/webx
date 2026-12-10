package serve

// index_set.go — the per-tenant page index behind max_age, change_tracking,
// /similar and /pages/md. The deployment owner (env key) and unauthenticated
// single-tenant use share the default corpus the CLI populates; every other
// key gets its own file, so one tenant's snapshots can never answer
// another's lookups.
//
// Handles are an LRU bounded by WEBX_TENANT_INDEX_MAX (each holds a SQLite
// connection pool and file descriptors). A handle is reference-counted: only
// idle ones are evicted, so an in-flight request never loses its index.

import (
	"container/list"
	"sync"

	"github.com/kasyap1234/webx/web/index"
)

const defaultTenantIndexMax = 64

type indexSet struct {
	max  int
	open func(path string) (*index.Index, error) // index.Open; swapped in tests

	mu      sync.Mutex
	entries map[string]*indexEntry // by file path
	lru     *list.List             // of *indexEntry, front = most recent
	closed  bool
}

type indexEntry struct {
	path string
	once sync.Once
	idx  *index.Index
	err  error
	refs int           // guarded by indexSet.mu
	elem *list.Element // guarded by indexSet.mu
}

func newIndexSet() *indexSet {
	return &indexSet{
		max:     envInt("WEBX_TENANT_INDEX_MAX", defaultTenantIndexMax),
		open:    index.Open,
		entries: map[string]*indexEntry{},
		lru:     list.New(),
	}
}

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

// For leases the tenant's index. release must be called when the caller is
// done with it (it is idempotent); the index is nil — and release a no-op —
// when it cannot be opened.
func (is *indexSet) For(owner string) (idx *index.Index, release func()) {
	path, ok := indexPath(owner)
	if !ok {
		return nil, func() {}
	}
	e := is.acquire(path)
	if e == nil {
		return nil, func() {}
	}
	e.once.Do(func() { e.idx, e.err = is.open(path) })
	if e.err != nil {
		is.release(e)
		return nil, func() {}
	}
	var once sync.Once
	return e.idx, func() { once.Do(func() { is.release(e) }) }
}

func (is *indexSet) acquire(path string) *indexEntry {
	is.mu.Lock()
	defer is.mu.Unlock()
	if is.closed {
		return nil
	}
	e := is.entries[path]
	if e == nil {
		e = &indexEntry{path: path}
		e.elem = is.lru.PushFront(e)
		is.entries[path] = e
	} else {
		is.lru.MoveToFront(e.elem)
	}
	e.refs++
	return e
}

// release drops a lease, then evicts idle handles beyond the cap. An entry
// whose open failed is dropped so the next request retries instead of
// caching the error; after Close the last release closes the handle.
func (is *indexSet) release(e *indexEntry) {
	is.mu.Lock()
	e.refs--
	var victims []*indexEntry
	if e.refs == 0 && (e.err != nil || is.closed) {
		is.removeLocked(e)
		victims = append(victims, e)
	}
	victims = append(victims, is.trimLocked()...)
	is.mu.Unlock()
	closeAll(victims)
}

// trimLocked removes idle least-recently-used entries until within the cap.
func (is *indexSet) trimLocked() []*indexEntry {
	var out []*indexEntry
	for el := is.lru.Back(); el != nil && is.lru.Len() > is.max; {
		e, prev := el.Value.(*indexEntry), el.Prev()
		if e.refs == 0 {
			is.removeLocked(e)
			out = append(out, e)
		}
		el = prev
	}
	return out
}

func (is *indexSet) removeLocked(e *indexEntry) {
	if e.elem == nil {
		return
	}
	is.lru.Remove(e.elem)
	e.elem = nil
	delete(is.entries, e.path)
}

func closeAll(es []*indexEntry) {
	for _, e := range es {
		if e.idx != nil {
			_ = e.idx.Close()
		}
	}
}

// Close stops handing out indexes and closes every idle one; handles still
// leased are closed by their last release.
func (is *indexSet) Close() {
	is.mu.Lock()
	is.closed = true
	var idle []*indexEntry
	for _, e := range is.entries {
		if e.refs == 0 {
			is.removeLocked(e)
			idle = append(idle, e)
		}
	}
	is.mu.Unlock()
	closeAll(idle)
}
