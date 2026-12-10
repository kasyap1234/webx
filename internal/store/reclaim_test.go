package store

import (
	"context"
	"testing"
	"time"
)

// Regression: reclaiming a crashed worker's job must discard its partial
// pages and progress, or the retry double-counts them.
func TestReclaimDiscardsPartialPages(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	if err := st.CreateJob(ctx, &Job{ID: "j1", Kind: "crawl"}); err != nil {
		t.Fatal(err)
	}
	j, err := st.ClaimJob(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutPage(ctx, "j1", j.Token, JobPage{URL: "https://a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE jobs SET lease_until=? WHERE id='j1'`, time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	j, err = st.ClaimJob(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if j.Done != 0 {
		t.Fatalf("reclaimed job done = %d, want 0", j.Done)
	}
	if pages, _ := st.Pages(ctx, "j1", 10, 0); len(pages) != 0 {
		t.Fatalf("partial pages survived reclaim: %d", len(pages))
	}
}
