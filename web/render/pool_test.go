package render

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeBrowser is a handle that records its lifecycle.
type fakeBrowser struct {
	key    poolKey
	dead   atomic.Bool
	closes atomic.Int32
}

func (f *fakeBrowser) Alive(context.Context) bool { return !f.dead.Load() }
func (f *fakeBrowser) Close() error               { f.closes.Add(1); return nil }

// fakeLauncher counts launches and keeps every browser it made.
type fakeLauncher struct {
	mu      sync.Mutex
	made    []*fakeBrowser
	launchs atomic.Int32
	delay   time.Duration
	fail    error
	block   chan struct{} // when non-nil, launches wait for it
}

func (l *fakeLauncher) launch(ctx context.Context, k poolKey) (handle, error) {
	l.launchs.Add(1)
	if l.block != nil {
		select {
		case <-l.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	time.Sleep(l.delay)
	if l.fail != nil {
		return nil, l.fail
	}
	b := &fakeBrowser{key: k}
	l.mu.Lock()
	l.made = append(l.made, b)
	l.mu.Unlock()
	return b, nil
}

func (l *fakeLauncher) browser(i int) *fakeBrowser {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.made[i]
}

func keyN(n string) poolKey { return poolKey{engine: "chrome", profile: n} }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPoolSingleflightLaunch(t *testing.T) {
	fl := &fakeLauncher{delay: 50 * time.Millisecond}
	p := newPool(2, fl.launch)
	var wg sync.WaitGroup
	leases := make([]*lease, 16)
	for i := range leases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := p.acquire(context.Background(), keyN("a"))
			if err != nil {
				t.Error(err)
				return
			}
			leases[i] = l
		}()
	}
	wg.Wait()
	if n := fl.launchs.Load(); n != 1 {
		t.Fatalf("launches = %d, want 1 (singleflight)", n)
	}
	for _, l := range leases {
		l.Release()
	}
}

func TestPoolLaunchOutsideLock(t *testing.T) {
	// A slow launch for key "slow" must not block acquiring key "fast".
	slow := make(chan struct{})
	p := newPool(2, func(ctx context.Context, k poolKey) (handle, error) {
		if k.profile == "slow" {
			<-slow
		}
		return &fakeBrowser{key: k}, nil
	})
	defer close(slow)
	go func() { _, _ = p.acquire(context.Background(), keyN("slow")) }()
	waitFor(t, "slow entry registered", func() bool { return p.size() == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	l, err := p.acquire(ctx, keyN("fast"))
	if err != nil {
		t.Fatalf("fast acquire blocked behind slow launch: %v", err)
	}
	l.Release()
}

func TestPoolLRUEvictsIdleAndCloses(t *testing.T) {
	fl := &fakeLauncher{}
	p := newPool(2, fl.launch)
	ctx := context.Background()
	for _, k := range []string{"a", "b"} {
		l, err := p.acquire(ctx, keyN(k))
		if err != nil {
			t.Fatal(err)
		}
		l.Release()
	}
	// Touch "a" so "b" is the least recently used.
	l, _ := p.acquire(ctx, keyN("a"))
	l.Release()
	l, err := p.acquire(ctx, keyN("c"))
	if err != nil {
		t.Fatal(err)
	}
	l.Release()

	if p.size() != 2 {
		t.Fatalf("size = %d, want 2", p.size())
	}
	waitFor(t, "b closed", func() bool { return fl.browser(1).closes.Load() == 1 })
	if fl.browser(0).closes.Load() != 0 {
		t.Fatal("recently used browser a was evicted")
	}
}

func TestPoolLeasedEntryNotEvictedUntilRelease(t *testing.T) {
	fl := &fakeLauncher{}
	p := newPool(1, fl.launch)
	ctx := context.Background()
	a, err := p.acquire(ctx, keyN("a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.acquire(ctx, keyN("b")) // over cap: a is leased
	if err != nil {
		t.Fatal(err)
	}
	if fl.browser(0).closes.Load() != 0 {
		t.Fatal("leased browser closed under its user")
	}
	a.Release() // now idle and over cap -> evicted and closed
	waitFor(t, "a closed after release", func() bool { return fl.browser(0).closes.Load() == 1 })
	b.Release()
	if p.size() != 1 {
		t.Fatalf("size = %d, want 1", p.size())
	}
}

func TestPoolRetainKeepsBrowserAlive(t *testing.T) {
	fl := &fakeLauncher{}
	p := newPool(1, fl.launch)
	ctx := context.Background()
	a, _ := p.acquire(ctx, keyN("a"))
	pin := a.Retain() // e.g. a page session pinning its browser
	a.Release()
	other, _ := p.acquire(ctx, keyN("b")) // over cap, but a is pinned
	other.Release()

	// The idle newcomer is the one evicted; the pinned browser survives.
	waitFor(t, "b evicted", func() bool { return fl.browser(1).closes.Load() == 1 })
	if fl.browser(0).closes.Load() != 0 {
		t.Fatal("retained browser was closed")
	}
	pin.Release()
	pin.Release() // idempotent
	time.Sleep(20 * time.Millisecond)
	if fl.browser(0).closes.Load() != 0 || p.size() != 1 {
		t.Fatal("browser within the cap must stay pooled after its last lease")
	}
}

func TestPoolLaunchErrorNotCached(t *testing.T) {
	boom := errors.New("no chrome")
	fl := &fakeLauncher{fail: boom}
	p := newPool(2, fl.launch)
	if _, err := p.acquire(context.Background(), keyN("a")); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if p.size() != 0 {
		t.Fatal("failed launch left an entry behind")
	}
	fl.fail = nil
	l, err := p.acquire(context.Background(), keyN("a"))
	if err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	l.Release()
}

func TestPoolLaunchPanicBecomesError(t *testing.T) {
	p := newPool(1, func(context.Context, poolKey) (handle, error) { panic("rod exploded") })
	if _, err := p.acquire(context.Background(), keyN("a")); err == nil {
		t.Fatal("want error from panicking launch")
	}
}

func TestPoolRelaunchesDeadBrowser(t *testing.T) {
	fl := &fakeLauncher{}
	p := newPool(2, fl.launch)
	ctx := context.Background()
	l, _ := p.acquire(ctx, keyN("a"))
	l.Release()
	fl.browser(0).dead.Store(true)

	l, err := p.acquire(ctx, keyN("a"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if fl.launchs.Load() != 2 {
		t.Fatalf("launches = %d, want relaunch after death", fl.launchs.Load())
	}
	waitFor(t, "dead browser closed", func() bool { return fl.browser(0).closes.Load() == 1 })
}

func TestPoolAcquireHonoursContext(t *testing.T) {
	fl := &fakeLauncher{block: make(chan struct{})}
	p := newPool(1, fl.launch)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := p.acquire(ctx, keyN("a")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline", err)
	}
	close(fl.block) // launch still completes; the browser stays pooled and warm
	waitFor(t, "launch finished", func() bool {
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return len(fl.made) == 1
	})
	l, err := p.acquire(context.Background(), keyN("a"))
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
	if fl.launchs.Load() != 1 {
		t.Fatal("abandoned launch was repeated instead of reused")
	}
}

func TestPoolShutdownClosesEverything(t *testing.T) {
	fl := &fakeLauncher{}
	p := newPool(4, fl.launch)
	ctx := context.Background()
	held, _ := p.acquire(ctx, keyN("a"))
	idle, _ := p.acquire(ctx, keyN("b"))
	idle.Release()

	if err := p.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if n := fl.browser(i).closes.Load(); n != 1 {
			t.Fatalf("browser %d closed %d times", i, n)
		}
	}
	held.Release() // must not double-close
	time.Sleep(20 * time.Millisecond)
	if n := fl.browser(0).closes.Load(); n != 1 {
		t.Fatalf("held browser closed %d times after release", n)
	}
	if _, err := p.acquire(ctx, keyN("c")); !errors.Is(err, errShutdown) {
		t.Fatalf("acquire after shutdown: %v", err)
	}
}

func TestPoolShutdownDuringLaunchClosesLateBrowser(t *testing.T) {
	fl := &fakeLauncher{delay: 80 * time.Millisecond}
	p := newPool(2, fl.launch)
	go func() { _, _ = p.acquire(context.Background(), keyN("a")) }()
	waitFor(t, "launch started", func() bool { return fl.launchs.Load() == 1 })

	if err := p.shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := fl.browser(0).closes.Load(); n != 1 {
		t.Fatalf("late browser closed %d times, want 1", n)
	}
}

func TestPoolShutdownHonoursContext(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	p := newPool(1, func(ctx context.Context, k poolKey) (handle, error) {
		return &slowCloser{stuck}, nil
	})
	l, _ := p.acquire(context.Background(), keyN("a"))
	l.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := p.shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline", err)
	}
}

type slowCloser struct{ release chan struct{} }

func (s *slowCloser) Alive(context.Context) bool { return true }
func (s *slowCloser) Close() error               { <-s.release; return nil }

func TestSemaphoreBoundsAndHonoursContext(t *testing.T) {
	s := newSemaphore(2)
	ctx := context.Background()
	if err := s.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := s.acquire(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("third acquire = %v, want deadline", err)
	}
	s.release()
	if err := s.acquire(ctx); err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
}

func TestRecoverPanic(t *testing.T) {
	f := func() (err error) {
		defer recoverPanic(&err)
		panic("boom")
	}
	if err := f(); err == nil || err.Error() == "" {
		t.Fatal("panic not converted")
	}
	g := func() (err error) {
		defer recoverPanic(&err)
		return nil
	}
	if g() != nil {
		t.Fatal("clean return must stay nil")
	}
}
