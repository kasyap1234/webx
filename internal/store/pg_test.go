package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// TestPostgresContract runs the ownership/lease/keyset contract against a
// real Postgres. Set WEBX_TEST_PG_DSN to enable; otherwise it is skipped.
func TestPostgresContract(t *testing.T) {
	dsn := os.Getenv("WEBX_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("WEBX_TEST_PG_DSN not set")
	}
	st, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	id := NewID()
	if err := st.CreateJob(ctx, &Job{ID: id, OwnerID: "keyA", Kind: "crawl"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetJobFor(ctx, "keyB", id); err == nil {
		t.Fatal("keyB read keyA's job")
	}
	if j, err := st.GetJobFor(ctx, AnyOwner, id); err != nil || j.OwnerID != "keyA" {
		t.Fatalf("admin read: %v %v", j, err)
	}
	j, err := st.ClaimJob(ctx, time.Hour)
	for err == nil && j.ID != id { // other queued rows may predate this test
		j, err = st.ClaimJob(ctx, time.Hour)
	}
	if err != nil && !errors.Is(err, ErrNoJob) {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := st.PutPage(ctx, id, j.Token, JobPage{URL: "u"}); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := st.PagesAfter(ctx, id, 0, 2)
	rest, _ := st.PagesAfter(ctx, id, first[len(first)-1].ID, 2)
	if len(first) != 2 || len(rest) != 1 {
		t.Fatalf("keyset: %d + %d", len(first), len(rest))
	}
	if ok, _ := st.Transition(ctx, id, Completed, ""); !ok {
		t.Fatal("transition refused")
	}
}
