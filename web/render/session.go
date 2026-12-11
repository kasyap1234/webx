package render

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// pageSession is a named live tab — Steel/Browserbase session_id parity for
// multi-step agent flows: render with PageSession to keep the tab (login, SPA
// state) alive, then re-render with actions only (URL may be empty) to act on
// the live page. Names are opaque: any string is a distinct session, so
// callers can namespace them (e.g. "tenant:session") without collisions.
type pageSession struct {
	page     *rod.Page
	lease    *lease // pins the owning browser while the tab lives
	lastUsed time.Time
	busy     chan struct{}                     // capacity 1: held while a render uses the tab
	refs     map[string]proto.DOMBackendNodeID // @eN refs from the last a11y snapshot
	dead     bool                              // creation failed or evicted; waiters must retry

	gmu       sync.Mutex // guards guard/stopGuard (closeByName can race a render)
	guard     *guard     // SSRF interceptor kept installed for the tab's whole life
	stopGuard func()     // detaches guard; run when the tab is discarded or closed
}

// currentGuard returns the tab's long-lived interceptor, if one is installed.
func (s *pageSession) currentGuard() *guard {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	return s.guard
}

// setGuard records the long-lived interceptor and how to detach it.
func (s *pageSession) setGuard(g *guard, stop func()) {
	s.gmu.Lock()
	s.guard, s.stopGuard = g, stop
	s.gmu.Unlock()
}

// takeStopGuard hands out (once) the detach func.
func (s *pageSession) takeStopGuard() func() {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	stop := s.stopGuard
	s.stopGuard = nil
	return stop
}

type sessionKey struct {
	browser poolKey
	name    string
}

// sessionStore holds page sessions with a cap and idle TTL. Expiry is lazy on
// access plus a janitor goroutine that exists only while sessions do.
type sessionStore struct {
	mu       sync.Mutex
	max      int
	ttl      time.Duration
	now      func() time.Time
	m        map[sessionKey]*pageSession
	janitor  bool
	shutdown bool
}

var errSessionClosed = errors.New("render: page session closed while it was being created")

// discardPage closes a tab nobody owns; a var so tests can observe it.
var discardPage = closePage

var errTooManySessions = errors.New("render: too many live page sessions, all busy")

func newSessionStore(max int, ttl time.Duration) *sessionStore {
	return &sessionStore{max: max, ttl: ttl, now: time.Now, m: map[sessionKey]*pageSession{}}
}

// open returns the live tab for key locked for exclusive use (callers must
// call s.unlock), creating it with newPage when absent. created reports a
// fresh tab. A crashed tab is transparently replaced.
func (st *sessionStore) open(ctx context.Context, key sessionKey, l *lease,
	newPage func(context.Context) (*rod.Page, error)) (s *pageSession, created bool, err error) {
	for {
		st.mu.Lock()
		if st.shutdown {
			st.mu.Unlock()
			return nil, false, errShutdown
		}
		expired := st.sweepLocked(st.now())
		s, ok := st.m[key]
		if !ok {
			var evicted []*pageSession
			if evicted, err = st.makeRoomLocked(); err != nil {
				st.mu.Unlock()
				closeSessions(ctx, expired)
				return nil, false, err
			}
			expired = append(expired, evicted...)
			s = &pageSession{busy: make(chan struct{}, 1), lastUsed: st.now()}
			s.busy <- struct{}{} // created locked
			st.m[key] = s
			st.startJanitorLocked()
			st.mu.Unlock()
			closeSessions(ctx, expired)

			page, perr := newPage(ctx)
			if perr != nil {
				st.discard(key, s)
				<-s.busy // wake waiters; they see dead and retry
				return nil, false, perr
			}
			st.mu.Lock()
			if s.dead { // closed (ClosePageSession, shutdown, eviction) mid-creation
				st.mu.Unlock()
				discardPage(page)
				<-s.busy
				return nil, false, errSessionClosed
			}
			s.page, s.lease = page, l.Retain()
			st.mu.Unlock()
			return s, true, nil
		}
		st.mu.Unlock()
		closeSessions(ctx, expired)

		select {
		case s.busy <- struct{}{}:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		if st.isDead(s) {
			<-s.busy
			continue // evicted or failed while we waited — start over
		}
		// Health-check the tab — a crashed target must not poison the session.
		if _, herr := s.page.Context(ctx).Eval("() => 1"); herr != nil {
			if ctx.Err() != nil {
				<-s.busy
				return nil, false, ctx.Err()
			}
			st.discard(key, s)
			<-s.busy
			continue
		}
		return s, false, nil
	}
}

func (st *sessionStore) isDead(s *pageSession) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return s.dead
}

// unlock marks the render done and refreshes the idle clock.
func (st *sessionStore) unlock(s *pageSession) {
	st.mu.Lock()
	s.lastUsed = st.now()
	st.mu.Unlock()
	<-s.busy
}

// discard removes s (if still current) and closes its tab.
func (st *sessionStore) discard(key sessionKey, s *pageSession) {
	st.mu.Lock()
	if st.m[key] == s {
		delete(st.m, key)
	}
	s.dead = true
	st.mu.Unlock()
	closeSession(context.Background(), s)
}

// sweepLocked unlinks idle sessions past the TTL and returns them to close.
func (st *sessionStore) sweepLocked(now time.Time) []*pageSession {
	var out []*pageSession
	for k, s := range st.m {
		if len(s.busy) == 0 && now.Sub(s.lastUsed) > st.ttl {
			delete(st.m, k)
			s.dead = true
			out = append(out, s)
		}
	}
	return out
}

// makeRoomLocked evicts the stalest idle session when the store is full.
func (st *sessionStore) makeRoomLocked() ([]*pageSession, error) {
	if len(st.m) < st.max {
		return nil, nil
	}
	var oldestKey sessionKey
	var oldest *pageSession
	for k, s := range st.m {
		if len(s.busy) == 0 && (oldest == nil || s.lastUsed.Before(oldest.lastUsed)) {
			oldestKey, oldest = k, s
		}
	}
	if oldest == nil {
		return nil, errTooManySessions
	}
	delete(st.m, oldestKey)
	oldest.dead = true
	return []*pageSession{oldest}, nil
}

// startJanitorLocked runs a TTL sweeper for as long as sessions exist.
func (st *sessionStore) startJanitorLocked() {
	if st.janitor {
		return
	}
	st.janitor = true
	go func() {
		t := time.NewTicker(max(st.ttl/2, time.Second))
		defer t.Stop()
		for range t.C {
			st.mu.Lock()
			expired := st.sweepLocked(st.now())
			stop := st.shutdown || len(st.m) == 0
			if stop {
				st.janitor = false
			}
			st.mu.Unlock()
			closeSessions(context.Background(), expired)
			if stop {
				return
			}
		}
	}()
}

// closeByName kills every session called name, across browser configs.
func (st *sessionStore) closeByName(name string) {
	st.mu.Lock()
	var out []*pageSession
	for k, s := range st.m {
		if k.name == name {
			delete(st.m, k)
			s.dead = true
			out = append(out, s)
		}
	}
	st.mu.Unlock()
	closeSessions(context.Background(), out)
}

// closeAll shuts the store down, closing every tab.
func (st *sessionStore) closeAll(ctx context.Context) {
	st.mu.Lock()
	st.shutdown = true
	out := make([]*pageSession, 0, len(st.m))
	for k, s := range st.m {
		delete(st.m, k)
		s.dead = true
		out = append(out, s)
	}
	st.mu.Unlock()
	closeSessions(ctx, out)
}

func closeSessions(ctx context.Context, ss []*pageSession) {
	var wg sync.WaitGroup
	for _, s := range ss {
		wg.Add(1)
		go func() {
			defer wg.Done()
			closeSession(ctx, s)
		}()
	}
	wg.Wait()
}

// closeSession closes the tab (bounded) and unpins its browser. Safe to call
// on a session whose page never got created.
func closeSession(ctx context.Context, s *pageSession) {
	if stop := s.takeStopGuard(); stop != nil {
		stop()
	}
	if s.page != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = s.page.Context(cctx).Close()
		cancel()
	}
	s.lease.Release()
}

// ClosePageSession kills every live tab named name (CLI/serve cleanup
// endpoint). Names are opaque; pass the exact string used to create it.
func ClosePageSession(name string) {
	getRuntime().sessions.closeByName(name)
}

// shortHash is a stable 8-hex-digit digest for disambiguating sanitized names.
func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}
