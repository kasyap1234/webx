package serve

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasyap1234/webx/internal/store"
	"github.com/kasyap1234/webx/web/netguard"
)

// Regression: complete must not fire the webhook after losing the lease
// (the new owner notifies), but must still notify for a cancelled job.
func TestCompleteWebhookOnlyForOwnerOrCancel(t *testing.T) {
	var hits atomic.Int64
	recv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer recv.Close()

	st := mustStore(t)
	s := newServerWith(t, st, Options{Policy: &netguard.Policy{}})
	ctx := context.Background()
	run := func(id string, token int64) {
		r := &jobRun{s: s, job: &store.Job{ID: id, Token: token}, parent: ctx, ctx: ctx, cancel: func() {}}
		r.complete(recv.URL, "")
		if err := s.hooks.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// lease lost: stale token 1 after a reclaim bumped it to 2
	_ = st.CreateJob(ctx, &store.Job{ID: "lost", Kind: "crawl"})
	if _, err := st.ClaimJob(ctx, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := st.ClaimJob(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	run("lost", 1)
	if hits.Load() != 0 {
		t.Fatalf("webhook fired after lease loss: %d", hits.Load())
	}

	// cancelled while running: still notifies
	_ = st.CreateJob(ctx, &store.Job{ID: "cancelled", Kind: "crawl"})
	j, err := st.ClaimJob(ctx, time.Hour)
	if err != nil || j.ID != "cancelled" {
		t.Fatalf("claim: %v %v", j, err)
	}
	if ok, _ := st.Transition(ctx, "cancelled", store.Cancelled, ""); !ok {
		t.Fatal("cancel refused")
	}
	run("cancelled", j.Token)
	if hits.Load() != 1 {
		t.Fatalf("cancelled job should notify once, got %d", hits.Load())
	}

	// normal completion
	_ = st.CreateJob(ctx, &store.Job{ID: "ok", Kind: "crawl"})
	j, _ = st.ClaimJob(ctx, time.Hour)
	run("ok", j.Token)
	if hits.Load() != 2 {
		t.Fatalf("completed job should notify, got %d", hits.Load())
	}
}
