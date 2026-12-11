package render

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
)

// errShutdown is returned for any acquire after Shutdown.
var errShutdown = errors.New("render: shut down")

// handle is one live browser as the pool sees it — an abstraction so the
// LRU/singleflight/eviction logic is unit-testable without a real Chrome.
type handle interface {
	// Alive reports whether the browser still answers on its control channel.
	Alive(ctx context.Context) bool
	// Close releases the browser and every OS resource behind it
	// (processes are killed and reaped).
	Close() error
}

// launchFunc starts one browser for key. ctx is the pool's lifetime context,
// not any caller's: a launch is shared by every concurrent caller of the key.
type launchFunc func(ctx context.Context, key poolKey) (handle, error)

// poolKey is the full identity of a browser configuration; anything that
// changes how a browser is launched must be part of it. Fields irrelevant to
// an engine are left zero so equivalent requests share one browser.
type poolKey struct {
	engine   string // chrome | lightpanda | cdp
	endpoint string // chrome binary (chrome) or control URL (cdp, lightpanda)
	proxy    string
	profile  string
	stealth  bool
	skipTLS  bool
	headless bool
}

type poolEntry struct {
	key     poolKey
	h       handle
	ready   chan struct{} // closed once launch finished (h or err set)
	err     error
	refs    int // outstanding leases; an entry is only closed at zero
	evicted bool
	closed  bool // close already claimed — exactly one closer per handle
	elem    *list.Element
}

// pool is an LRU of browsers with per-key singleflight launches. Launches run
// outside the lock so one slow Chrome start never blocks renders on another
// browser; eviction is deferred while leases are outstanding so a render (or
// a page session) never loses its browser mid-flight.
type pool struct {
	mu      sync.Mutex
	max     int
	lru     *list.List // front = most recently used
	entries map[poolKey]*poolEntry
	launch  launchFunc
	ctx     context.Context // lifetime of launched browsers
	cancel  context.CancelFunc
	closed  bool
	wg      sync.WaitGroup // in-flight launches and background closes
}

func newPool(max int, launch launchFunc) *pool {
	ctx, cancel := context.WithCancel(context.Background())
	return &pool{
		max: max, lru: list.New(), entries: map[poolKey]*poolEntry{},
		launch: launch, ctx: ctx, cancel: cancel,
	}
}

// lease pins a browser against eviction until Release.
type lease struct {
	p    *pool
	e    *poolEntry
	once sync.Once
}

// Handle returns the leased browser.
func (l *lease) Handle() handle { return l.e.h }

// Release is idempotent and nil-safe.
func (l *lease) Release() {
	if l != nil {
		l.once.Do(func() { l.p.release(l.e) })
	}
}

// Retain takes an additional, independently released lease on the same
// browser — used by page sessions that outlive the render that made them.
func (l *lease) Retain() *lease {
	l.p.mu.Lock()
	l.e.refs++
	l.p.mu.Unlock()
	return &lease{p: l.p, e: l.e}
}

// acquire returns a lease on the browser for key, launching it at most once
// across concurrent callers. A browser that died since its last use is
// replaced transparently.
func (p *pool) acquire(ctx context.Context, key poolKey) (*lease, error) {
	for attempt := 0; attempt < 2; attempt++ {
		e, victims, err := p.join(key)
		if err != nil {
			return nil, err
		}
		p.closeAsync(victims)

		select {
		case <-e.ready:
		case <-ctx.Done():
			p.release(e)
			return nil, ctx.Err()
		}
		if e.err != nil {
			p.release(e)
			return nil, e.err
		}
		// A dead caller ctx makes Alive fail on its own; that says nothing
		// about the browser, so never drop a healthy one because of it.
		if err := ctx.Err(); err != nil {
			p.release(e)
			return nil, err
		}
		if e.h.Alive(ctx) {
			return &lease{p: p, e: e}, nil
		}
		if err := ctx.Err(); err != nil { // ctx died during the probe
			p.release(e)
			return nil, err
		}
		p.drop(e)
		p.release(e)
	}
	return nil, fmt.Errorf("render: %s browser keeps dying on launch", key.engine)
}

// join takes a ref on key's entry, creating it (and scheduling its launch)
// when absent. Returned victims were evicted to stay within max.
func (p *pool) join(key poolKey) (*poolEntry, []*poolEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, nil, errShutdown
	}
	if e, ok := p.entries[key]; ok {
		e.refs++
		p.lru.MoveToFront(e.elem)
		return e, nil, nil
	}
	e := &poolEntry{key: key, ready: make(chan struct{}), refs: 1}
	e.elem = p.lru.PushFront(e)
	p.entries[key] = e
	p.wg.Add(1)
	go p.run(e)
	return e, p.evictLocked(), nil
}

// run performs the launch outside the lock and publishes the outcome.
func (p *pool) run(e *poolEntry) {
	defer p.wg.Done()
	h, err := p.safeLaunch(e.key)

	p.mu.Lock()
	if err != nil {
		e.err = err
		p.removeLocked(e)
	} else {
		e.h = h
	}
	close(e.ready)
	stale := err == nil && e.evicted && p.claimLocked(e)
	p.mu.Unlock()
	if stale { // shut down while launching
		_ = h.Close()
	}
}

// safeLaunch converts a panic in the launch path into an error so a rod bug
// can't strand the entry's waiters.
func (p *pool) safeLaunch(key poolKey) (h handle, err error) {
	defer recoverPanic(&err)
	return p.launch(p.ctx, key)
}

// drop retires a dead entry so the next acquire relaunches.
func (p *pool) drop(e *poolEntry) {
	p.mu.Lock()
	p.removeLocked(e)
	p.mu.Unlock()
}

func (p *pool) release(e *poolEntry) {
	p.mu.Lock()
	e.refs--
	var victims []*poolEntry
	if e.evicted && e.refs == 0 && p.claimLocked(e) {
		victims = []*poolEntry{e}
	} else {
		victims = p.evictLocked()
	}
	p.mu.Unlock()
	p.closeAsync(victims)
}

// removeLocked unlinks e; idempotent.
func (p *pool) removeLocked(e *poolEntry) {
	e.evicted = true
	if cur, ok := p.entries[e.key]; ok && cur == e {
		delete(p.entries, e.key)
	}
	if e.elem != nil {
		p.lru.Remove(e.elem)
		e.elem = nil
	}
}

// evictLocked unlinks least-recently-used idle entries until within max and
// returns those ready to close. Entries still leased stay (the pool may sit
// briefly over max) and are closed by their last Release.
func (p *pool) evictLocked() []*poolEntry {
	var victims []*poolEntry
	for el := p.lru.Back(); el != nil && len(p.entries) > p.max; {
		e := el.Value.(*poolEntry)
		el = el.Prev()
		if e.refs > 0 {
			continue
		}
		p.removeLocked(e)
		if p.claimLocked(e) {
			victims = append(victims, e)
		}
	}
	return victims
}

// claimLocked reserves the right to close e's handle; false when there is
// nothing to close yet (launch in flight — run() closes it) or another path
// already claimed it.
func (p *pool) claimLocked(e *poolEntry) bool {
	if e.h == nil || e.closed {
		return false
	}
	e.closed = true
	return true
}

func (p *pool) closeAsync(victims []*poolEntry) {
	for _, e := range victims {
		p.wg.Add(1)
		go func(h handle) {
			defer p.wg.Done()
			_ = h.Close()
		}(e.h)
	}
}

// shutdown closes every browser and refuses further acquires. It returns when
// all closes finished or ctx expired (processes are still being killed in the
// background in that case).
func (p *pool) shutdown(ctx context.Context) error {
	p.mu.Lock()
	p.closed = true
	var victims []*poolEntry
	for _, e := range p.entries {
		victims = append(victims, e)
	}
	claimed := victims[:0]
	for _, e := range victims {
		p.removeLocked(e)
		if p.claimLocked(e) { // in-flight launches are closed by run()
			claimed = append(claimed, e)
		}
	}
	p.mu.Unlock()
	p.cancel()
	p.closeAsync(claimed)
	done := make(chan struct{})
	go func() { p.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// size reports live entries (tests).
func (p *pool) size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// ── tab semaphore ────────────────────────────────────────────────────────────

// semaphore bounds concurrent pages across all browsers.
type semaphore chan struct{}

func newSemaphore(n int) semaphore { return make(semaphore, n) }

func (s semaphore) acquire(ctx context.Context) error {
	select {
	case s <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("render: waiting for a free tab: %w", ctx.Err())
	}
}

func (s semaphore) release() { <-s }

// recoverPanic converts a panic (rod's Must* family and CDP bugs panic) into
// an error. Use as `defer recoverPanic(&err)` at every public entry point.
func recoverPanic(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("render: browser panic: %v", r)
	}
}
