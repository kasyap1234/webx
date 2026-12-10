package serve

import (
	"context"
	"testing"
	"time"

	"github.com/kasyap1234/webx/internal/store"
)

// Regression: schedule params get the same session-name check as /batch.
func TestScheduleRejectsBadSessionName(t *testing.T) {
	s := newServerWith(t, mustStore(t), Options{APIKey: "master"})
	code, out := doJSON(t, s.Handler(), "POST", "/schedules",
		`{"cron":"0 3 * * *","action":"batch","params":{"urls":["http://8.8.8.8/"],"options":{"session":"../evil"}}}`, "master")
	if code != 400 {
		t.Fatalf("bad session name: %d %v, want 400", code, out)
	}
}

// Regression: PATCH /keys/{id} validates role like POST /keys.
func TestKeysPatchRejectsUnknownRole(t *testing.T) {
	e := newTenantEnv(t)
	_, id := e.mint(t, "a")
	if code, _ := e.do(t, "PATCH", "/keys/"+id, `{"role":"root"}`, "master"); code != 400 {
		t.Fatalf("unknown role = %d, want 400", code)
	}
	if code, _ := e.do(t, "PATCH", "/keys/"+id, `{"role":"member"}`, "master"); code != 200 {
		t.Fatalf("member role = %d, want 200", code)
	}
}

// Regression: a rename must not write back the NextRun it read before the
// scheduler advanced it.
func TestSchedulePatchKeepsNextRun(t *testing.T) {
	st := mustStore(t)
	s := newServerWith(t, st, Options{APIKey: "master"})
	h := s.Handler()
	_, out := doJSON(t, h, "POST", "/schedules",
		`{"name":"n","cron":"0 3 * * *","action":"crawl","params":{"url":"http://8.8.8.8/"}}`, "master")
	id := out["data"].(map[string]any)["id"].(string)
	ctx := context.Background()
	moved := time.Now().Add(100 * time.Hour).Truncate(time.Second)
	if err := st.UpdateSchedule(ctx, id, func(u *store.Schedule) { u.NextRun = moved }); err != nil {
		t.Fatal(err)
	}
	if code, _ := doJSON(t, h, "PATCH", "/schedules/"+id, `{"name":"renamed"}`, "master"); code != 200 {
		t.Fatalf("patch: %d", code)
	}
	got, _ := st.GetSchedule(ctx, id)
	if got.Name != "renamed" || !got.NextRun.Equal(moved) {
		t.Fatalf("name=%q next_run=%v, want renamed and %v", got.Name, got.NextRun, moved)
	}
}
