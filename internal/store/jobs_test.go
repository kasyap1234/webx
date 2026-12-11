package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTestSQLite(t *testing.T) *SQLite {
	t.Helper()
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestOwnerScoping(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	if err := st.CreateJob(ctx, &Job{ID: "a1", OwnerID: "keyA", Kind: "crawl"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetJobFor(ctx, "keyB", "a1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("keyB read keyA's job: %v", err)
	}
	if _, err := st.GetJobFor(ctx, "keyA", "a1"); err != nil {
		t.Fatalf("owner read: %v", err)
	}
	if _, err := st.GetJobFor(ctx, AnyOwner, "a1"); err != nil {
		t.Fatalf("admin read: %v", err)
	}
	if js, _ := st.ListJobsFor(ctx, "keyB", 10); len(js) != 0 {
		t.Fatalf("keyB listed %d jobs", len(js))
	}
	if js, _ := st.ListJobsFor(ctx, AnyOwner, 10); len(js) != 1 {
		t.Fatalf("admin listed %d jobs", len(js))
	}
}

func TestIdempotencyScopedPerOwner(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	st.CreateJob(ctx, &Job{ID: "j1", OwnerID: "keyA", Kind: "crawl", IdemKey: "k"})
	if j, _ := st.JobByIdem(ctx, "keyA", "crawl", "k"); j == nil || j.ID != "j1" {
		t.Fatalf("owner lookup = %v", j)
	}
	if j, _ := st.JobByIdem(ctx, "keyB", "crawl", "k"); j != nil {
		t.Fatal("idempotency key leaked across owners")
	}
	if err := st.CreateJob(ctx, &Job{ID: "j2", OwnerID: "keyA", Kind: "crawl", IdemKey: "k"}); err == nil {
		t.Fatal("duplicate (owner, kind, key) accepted")
	}
	if err := st.CreateJob(ctx, &Job{ID: "j3", OwnerID: "keyB", Kind: "crawl", IdemKey: "k"}); err != nil {
		t.Fatalf("same key under another owner rejected: %v", err)
	}
}

func TestLeaseReclaim(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	st.CreateJob(ctx, &Job{ID: "j1", Kind: "crawl"})

	j, err := st.ClaimJob(ctx, time.Hour)
	if err != nil || j.ID != "j1" {
		t.Fatalf("claim: %v %v", j, err)
	}
	if _, err := st.ClaimJob(ctx, time.Hour); !errors.Is(err, ErrNoJob) {
		t.Fatalf("live lease was reclaimed: %v", err)
	}

	// A crashed worker never heartbeats: expire the lease.
	if _, err := st.db.Exec(`UPDATE jobs SET lease_until=? WHERE id='j1'`, time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	j, err = st.ClaimJob(ctx, time.Hour)
	if err != nil || j.ID != "j1" || j.Status != Running {
		t.Fatalf("expired lease not reclaimed: %v %v", j, err)
	}
	if ok, err := st.Heartbeat(ctx, "j1", j.Token, time.Hour); err != nil || !ok {
		t.Fatalf("heartbeat on running job = %v %v", ok, err)
	}
}

func TestTransitionNeverOverwritesCancel(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	st.CreateJob(ctx, &Job{ID: "j1", Kind: "crawl"})
	st.ClaimJob(ctx, time.Hour)
	if ok, _ := st.Transition(ctx, "j1", Cancelled, ""); !ok {
		t.Fatal("cancel of running job refused")
	}
	if ok, _ := st.Transition(ctx, "j1", Completed, ""); ok {
		t.Fatal("late finish overwrote the cancel")
	}
	if ok, _ := st.Heartbeat(ctx, "j1", 1, time.Hour); ok {
		t.Fatal("heartbeat succeeded on a cancelled job")
	}
	if j, _ := st.GetJob(ctx, "j1"); j.Status != Cancelled {
		t.Fatalf("status = %s", j.Status)
	}
}

func TestRequeueDiscardsPartialPages(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	st.CreateJob(ctx, &Job{ID: "j1", Kind: "crawl"})
	st.ClaimJob(ctx, time.Hour)
	st.PutPage(ctx, "j1", 1, JobPage{URL: "https://a"})
	if err := st.Requeue(ctx, "j1", 1); err != nil {
		t.Fatal(err)
	}
	j, _ := st.GetJob(ctx, "j1")
	if j.Status != Queued || j.Done != 0 {
		t.Fatalf("after requeue: %s done=%d", j.Status, j.Done)
	}
	if pages, _ := st.Pages(ctx, "j1", 10, 0); len(pages) != 0 {
		t.Fatalf("partial pages survived: %d", len(pages))
	}
}

func TestKeysetPagination(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	st.CreateJob(ctx, &Job{ID: "j1", Kind: "crawl"})
	// All pages land in the same second — the old created_at+OFFSET order
	// was unstable here.
	for i := 0; i < 7; i++ {
		st.PutPage(ctx, "j1", 0, JobPage{URL: string(rune('a' + i))})
	}
	var seen string
	var after int64
	for {
		pages, err := st.PagesAfter(ctx, "j1", after, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(pages) == 0 {
			break
		}
		for _, p := range pages {
			seen += p.URL
			after = p.ID
		}
	}
	if seen != "abcdefg" {
		t.Fatalf("keyset walk = %q, want abcdefg", seen)
	}
	if pages, _ := st.Pages(ctx, "j1", 2, 5); len(pages) != 2 || pages[0].URL != "f" {
		t.Fatalf("offset compat = %+v", pages)
	}
}

func TestClaimScheduleSingleWinner(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	due := time.Unix(time.Now().Add(-time.Minute).Unix(), 0)
	if err := st.CreateSchedule(ctx, &Schedule{ID: "s1", Cron: "* * * * *", Action: "crawl", Enabled: true, NextRun: due}); err != nil {
		t.Fatal(err)
	}
	next := due.Add(time.Hour)
	won, _ := st.ClaimSchedule(ctx, "s1", due, next, time.Now())
	lost, _ := st.ClaimSchedule(ctx, "s1", due, next, time.Now())
	if !won || lost {
		t.Fatalf("claims: first=%v second=%v, want true/false", won, lost)
	}
}

func TestMigrationsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = OpenSQLite(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()
	var n int
	st.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n)
	if n != len(sqliteMigrations) {
		t.Fatalf("recorded %d migrations, want %d", n, len(sqliteMigrations))
	}
}

func TestNewIDIs128BitRandom(t *testing.T) {
	a, b := NewID(), NewID()
	if len(a) != 32 || a == b {
		t.Fatalf("ids %q %q", a, b)
	}
}
