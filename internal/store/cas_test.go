package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// Regression: UpdateSchedule must not revert a concurrent scheduler claim.
func TestUpdateScheduleKeepsConcurrentClaim(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	t0 := time.Now().Add(time.Hour).Truncate(time.Second)
	sc := &Schedule{ID: "s1", Name: "old", Cron: "* * * * *", Action: "crawl", Params: json.RawMessage(`{}`), Enabled: true, NextRun: t0}
	if err := st.CreateSchedule(ctx, sc); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(time.Minute)
	first := true
	err := st.UpdateSchedule(ctx, "s1", func(u *Schedule) {
		if first { // the scheduler fires between our read and write
			first = false
			if ok, err := st.ClaimSchedule(ctx, "s1", t0, t1, t0); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
		}
		u.Name = "new"
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetSchedule(ctx, "s1")
	if got.Name != "new" || !got.NextRun.Equal(t1) {
		t.Fatalf("name=%q next_run=%v, want new and %v", got.Name, got.NextRun, t1)
	}
}

// Regression: UpdateKey must not drop a field changed by a concurrent PATCH.
func TestUpdateKeyKeepsConcurrentChange(t *testing.T) {
	st, ctx := openTestSQLite(t), context.Background()
	if err := st.CreateKey(ctx, &APIKey{ID: "k1", Name: "a", Prefix: "webx_k1", Hash: "h", Role: "member"}); err != nil {
		t.Fatal(err)
	}
	first := true
	err := st.UpdateKey(ctx, "k1", func(k *APIKey) {
		if first {
			first = false
			if err := st.UpdateKey(ctx, "k1", func(o *APIKey) { o.RPM = 77 }); err != nil {
				t.Fatal(err)
			}
		}
		k.Name = "b"
	})
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := st.ListKeys(ctx)
	if keys[0].Name != "b" || keys[0].RPM != 77 {
		t.Fatalf("name=%q rpm=%d, want b and 77", keys[0].Name, keys[0].RPM)
	}
}
