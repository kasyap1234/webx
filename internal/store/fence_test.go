package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// reclaim simulates a lapsed lease: the first holder is stale, the second
// owns the job.
func reclaim(t *testing.T, st *SQLite) (stale, fresh *Job) {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateJob(ctx, &Job{ID: "j1", Kind: "crawl"}); err != nil {
		t.Fatal(err)
	}
	stale, err := st.ClaimJob(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE jobs SET lease_until=0 WHERE id='j1'`); err != nil {
		t.Fatal(err)
	}
	if fresh, err = st.ClaimJob(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	return stale, fresh
}

func TestClaimTokenIsMonotonic(t *testing.T) {
	stale, fresh := reclaim(t, openTestSQLite(t))
	if stale.Token != 1 || fresh.Token != 2 {
		t.Fatalf("tokens = %d, %d; want 1, 2", stale.Token, fresh.Token)
	}
}

func TestStaleWorkerCannotWrite(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	stale, fresh := reclaim(t, st)

	if ok, err := st.Heartbeat(ctx, "j1", stale.Token, time.Hour); err != nil || ok {
		t.Fatalf("stale heartbeat = %v %v", ok, err)
	}
	if err := st.PutPage(ctx, "j1", stale.Token, JobPage{URL: "https://stale"}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale PutPage err = %v", err)
	}
	if err := st.SetTotal(ctx, "j1", stale.Token, 9); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale SetTotal err = %v", err)
	}
	if err := st.SetResult(ctx, "j1", stale.Token, "x"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale SetResult err = %v", err)
	}
	if err := st.Requeue(ctx, "j1", stale.Token); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale Requeue err = %v", err)
	}
	if ok, err := st.Finish(ctx, "j1", stale.Token, Failed, "late"); err != nil || ok {
		t.Fatalf("stale Finish = %v %v", ok, err)
	}

	j, _ := st.GetJob(ctx, "j1")
	if j.Status != Running || j.Done != 0 || j.Total != 0 || j.Result != "" {
		t.Fatalf("stale worker clobbered the job: %+v", j)
	}
	if pages, _ := st.Pages(ctx, "j1", 10, 0); len(pages) != 0 {
		t.Fatalf("stale page persisted: %d", len(pages))
	}

	if err := st.PutPage(ctx, "j1", fresh.Token, JobPage{URL: "https://ok"}); err != nil {
		t.Fatalf("holder PutPage: %v", err)
	}
	if ok, err := st.Finish(ctx, "j1", fresh.Token, Completed, ""); err != nil || !ok {
		t.Fatalf("holder Finish = %v %v", ok, err)
	}
}
