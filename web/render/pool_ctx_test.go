package render

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

// ctxAliveBrowser fails its liveness probe when the probe's ctx is dead, like
// the real CDP probe does.
type ctxAliveBrowser struct{ closes atomic.Int32 }

func (b *ctxAliveBrowser) Alive(ctx context.Context) bool { return ctx.Err() == nil }
func (b *ctxAliveBrowser) Close() error                   { b.closes.Add(1); return nil }

func TestPoolDeadCallerContextKeepsHealthyBrowser(t *testing.T) {
	var launches atomic.Int32
	b := &ctxAliveBrowser{}
	p := newPool(2, func(context.Context, poolKey) (handle, error) {
		launches.Add(1)
		return b, nil
	})
	l, err := p.acquire(context.Background(), keyN("a"))
	if err != nil {
		t.Fatal(err)
	}
	l.Release()

	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.acquire(dead, keyN("a")); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire with dead ctx: %v", err)
	}
	if b.closes.Load() != 0 {
		t.Fatal("a healthy browser was closed because the caller's ctx was dead")
	}
	l, err = p.acquire(context.Background(), keyN("a"))
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
	if launches.Load() != 1 {
		t.Fatalf("browser relaunched %d times, want 1", launches.Load())
	}
}
