package serve

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kasyap1234/webx/internal/store"
	"github.com/kasyap1234/webx/web/fetch"
)

// Regression: a panic inside a batch worker goroutine used to crash the
// whole process; it must fail the job instead.
func TestBatchPanicFailsJobNotProcess(t *testing.T) {
	stubFetch(t, func(context.Context, fetch.FetchRequest) (*fetch.Document, error) {
		panic("boom")
	})
	st := mustStore(t)
	s := newServerWith(t, st, Options{})
	ctx := context.Background()
	params, _ := json.Marshal(map[string]any{"urls": []string{publicSeed, publicSeed + "x", publicSeed + "y"}})
	if err := st.CreateJob(ctx, &store.Job{ID: "b1", Kind: "batch", Params: params}); err != nil {
		t.Fatal(err)
	}
	job, err := st.ClaimJob(ctx, leaseTTL)
	if err != nil {
		t.Fatal(err)
	}
	s.execute(ctx, job)
	got, _ := st.GetJob(ctx, "b1")
	if got.Status != store.Failed {
		t.Fatalf("status = %s, want failed", got.Status)
	}
}
