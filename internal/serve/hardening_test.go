package serve

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kasyap1234/webx/internal/testconf"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasyap1234/webx/internal/store"
	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/netguard"
	"github.com/kasyap1234/webx/web/search"
)

const (
	publicSeed  = "http://8.8.8.8/" // a routable literal: passes the guard with no DNS
	metadataURL = "http://169.254.169.254/latest/meta-data/"
)

type tenantEnv struct {
	srv *Server
	h   http.Handler
	st  store.Store
}

func newTenantEnv(t *testing.T) *tenantEnv {
	t.Helper()
	st := mustStore(t)
	srv := newServerWith(t, st, Options{APIKey: "master"})
	return &tenantEnv{srv: srv, h: srv.Handler(), st: st}
}

func (e *tenantEnv) do(t *testing.T, method, path, body, key string, hdr ...string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.NewDecoder(rec.Body).Decode(&out)
	return rec.Code, out
}

// mint creates a member key and returns (secret, id).
func (e *tenantEnv) mint(t *testing.T, name string) (string, string) {
	t.Helper()
	code, out := e.do(t, "POST", "/keys", `{"name":"`+name+`"}`, "master")
	if code != 200 {
		t.Fatalf("mint %s: %d %v", name, code, out)
	}
	return out["key"].(string), out["record"].(map[string]any)["id"].(string)
}

func TestTenantIsolation(t *testing.T) {
	e := newTenantEnv(t)
	keyA, _ := e.mint(t, "a")
	keyB, _ := e.mint(t, "b")

	code, out := e.do(t, "POST", "/crawl", `{"url":"`+publicSeed+`","limit":2}`, keyA)
	if code != 200 {
		t.Fatalf("A submit: %d %v", code, out)
	}
	id := out["id"].(string)

	for _, c := range []struct{ method, path string }{
		{"GET", "/crawl/" + id},
		{"GET", "/v2/crawl/" + id},
		{"GET", "/crawl/" + id + "/errors"},
		{"GET", "/crawl/" + id + "/events"},
		{"POST", "/crawl/" + id + "/retry"},
		{"POST", "/crawl/" + id + "/cancel"},
	} {
		if code, _ := e.do(t, c.method, c.path, `{}`, keyB); code != http.StatusNotFound {
			t.Errorf("B %s %s = %d, want 404", c.method, c.path, code)
		}
	}
	if _, out := e.do(t, "GET", "/jobs", "", keyB); len(out["jobs"].([]any)) != 0 {
		t.Fatalf("B listed A's jobs: %v", out["jobs"])
	}
	if code, _ := e.do(t, "GET", "/crawl/"+id, "", keyA); code != 200 {
		t.Fatalf("owner read = %d", code)
	}
	if code, _ := e.do(t, "GET", "/crawl/"+id, "", "master"); code != 200 {
		t.Fatalf("admin read = %d", code)
	}
	// B's cancel attempt must not have touched A's job.
	if j, _ := e.st.GetJob(context.Background(), id); j.Status != store.Queued {
		t.Fatalf("A's job is %s after B's cancel", j.Status)
	}
}

func TestIdempotencyKeyScopedPerKey(t *testing.T) {
	e := newTenantEnv(t)
	keyA, _ := e.mint(t, "a")
	keyB, _ := e.mint(t, "b")
	body := `{"url":"` + publicSeed + `"}`
	_, a1 := e.do(t, "POST", "/crawl", body, keyA, "Idempotency-Key", "k1")
	_, a2 := e.do(t, "POST", "/crawl", body, keyA, "Idempotency-Key", "k1")
	_, b1 := e.do(t, "POST", "/crawl", body, keyB, "Idempotency-Key", "k1")
	if a1["id"] != a2["id"] || a2["warning"] == nil {
		t.Fatalf("same key did not replay: %v %v", a1, a2)
	}
	if b1["id"] == a1["id"] {
		t.Fatal("B's idempotent request resolved to A's job")
	}
}

func TestJobIDsAreRandom128Bit(t *testing.T) {
	e := newTenantEnv(t)
	_, out := e.do(t, "POST", "/crawl", `{"url":"`+publicSeed+`"}`, "master")
	if id := out["id"].(string); len(id) != 32 {
		t.Fatalf("job id %q is not 128-bit hex", id)
	}
}

func TestSSRFRefusedAtEveryJobEntry(t *testing.T) {
	e := newTenantEnv(t)
	for _, c := range []struct{ name, path, body string }{
		{"batch", "/batch/scrape", `{"urls":["` + metadataURL + `"]}`},
		{"v2 batch", "/v2/batch/scrape", `{"urls":["` + metadataURL + `"]}`},
		{"crawl", "/crawl", `{"url":"` + metadataURL + `"}`},
		{"extract urls", "/extract", `{"urls":["` + publicSeed + `","` + metadataURL + `"]}`},
		{"extract wildcard", "/extract", `{"url":"169.254.169.254/*"}`},
		{"agent urls", "/agent", `{"goal":"x","async":true,"urls":["` + metadataURL + `","` + publicSeed + `"]}`},
		{"agent single url sync", "/agent", `{"goal":"x","urls":["` + metadataURL + `"]}`},
		{"v2 agent", "/v2/agent", `{"prompt":"x","urls":["` + metadataURL + `"]}`},
		{"webhook", "/crawl", `{"url":"` + publicSeed + `","webhook_url":"` + metadataURL + `"}`},
		{"schedule", "/schedules", `{"cron":"* * * * *","action":"crawl","params":{"url":"` + metadataURL + `"}}`},
		{"schedule webhook", "/schedules", `{"cron":"* * * * *","action":"batch","params":{"urls":["` + publicSeed + `"]},"webhook_url":"` + metadataURL + `"}`},
	} {
		if code, out := e.do(t, "POST", c.path, c.body, "master"); code != http.StatusForbidden {
			t.Errorf("%s: %d %v, want 403", c.name, code, out)
		}
	}
	if js, _ := e.st.ListJobs(context.Background(), 10); len(js) != 0 {
		t.Fatalf("%d jobs were created for refused targets", len(js))
	}
}

func TestRunnerRefusesMetadataEvenIfJobWasStoredDirectly(t *testing.T) {
	var fetched atomic.Int64
	stubFetch(t, func(_ context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
		fetched.Add(1)
		return &fetch.Document{URL: r.URL, FinalURL: r.URL, Markdown: "secret"}, nil
	})
	st := mustStore(t)
	s := newServer(t, st)
	ctx := context.Background()
	// A job that bypassed the HTTP edge entirely — e.g. a schedule created
	// before the policy existed.
	st.CreateJob(ctx, &store.Job{ID: "j", Kind: "batch", Params: json.RawMessage(
		`{"urls":["` + metadataURL + `","` + publicSeed + `"]}`)})
	job, err := st.ClaimJob(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s.execute(ctx, job)

	if got := fetched.Load(); got != 1 {
		t.Fatalf("fetcher called %d times, want 1 (metadata must be refused in the runner)", got)
	}
	pages, _ := st.Pages(ctx, "j", 10, 0)
	var refused, ok int
	for _, p := range pages {
		if strings.Contains(string(p.Meta), "target refused") {
			refused++
		} else if p.Body == "secret" {
			ok++
		}
		if p.URL == metadataURL && p.Body != "" {
			t.Fatal("metadata body was persisted")
		}
	}
	if refused != 1 || ok != 1 {
		t.Fatalf("pages = %+v", pages)
	}
}

func TestSchedulesRequireAdmin(t *testing.T) {
	e := newTenantEnv(t)
	member, _ := e.mint(t, "m")
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/schedules", `{"cron":"* * * * *","action":"crawl","params":{"url":"` + publicSeed + `"}}`},
		{"GET", "/schedules", ""},
		{"PATCH", "/schedules/x", `{"enabled":false}`},
		{"DELETE", "/schedules/x", ""},
	} {
		if code, _ := e.do(t, c.method, c.path, c.body, member); code != http.StatusForbidden {
			t.Errorf("member %s %s = %d, want 403", c.method, c.path, code)
		}
	}
}

func TestImpossibleCronRejected(t *testing.T) {
	e := newTenantEnv(t)
	code, out := e.do(t, "POST", "/schedules",
		`{"cron":"0 0 31 2 *","action":"crawl","params":{"url":"`+publicSeed+`"}}`, "master")
	if code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "never fires") {
		t.Fatalf("Feb 31 schedule = %d %v", code, out)
	}
}

func TestSchedulePatchHonorsStoredTimezone(t *testing.T) {
	e := newTenantEnv(t)
	_, out := e.do(t, "POST", "/schedules",
		`{"cron":"0 9 * * *","timezone":"Asia/Kolkata","action":"crawl","params":{"url":"`+publicSeed+`"}}`, "master")
	id := out["data"].(map[string]any)["id"].(string)
	if code, _ := e.do(t, "PATCH", "/schedules/"+id, `{"cron":"30 10 * * *"}`, "master"); code != 200 {
		t.Fatalf("patch = %d", code)
	}
	sc, err := e.st.GetSchedule(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	ist, _ := time.LoadLocation("Asia/Kolkata")
	if n := sc.NextRun.In(ist); n.Hour() != 10 || n.Minute() != 30 {
		t.Fatalf("next run %v is not 10:30 IST — stored timezone ignored", n)
	}
	if sc.Timezone != "Asia/Kolkata" {
		t.Fatalf("timezone clobbered: %q", sc.Timezone)
	}
}

func TestFireDueIsExactlyOnceAcrossReplicas(t *testing.T) {
	st := mustStore(t)
	ctx := context.Background()
	due := time.Unix(time.Now().Add(-time.Minute).Unix(), 0)
	st.CreateSchedule(ctx, &store.Schedule{
		ID: "s1", Cron: "* * * * *", Action: "crawl", Enabled: true, NextRun: due,
		Params: json.RawMessage(`{"url":"` + publicSeed + `","limit":3}`),
	})
	replicas := []*Server{newServer(t, st), newServer(t, st), newServer(t, st), newServer(t, st)}
	var wg sync.WaitGroup
	for _, r := range replicas {
		wg.Add(1)
		go func() { defer wg.Done(); r.fireDue(ctx, time.Now()) }()
	}
	wg.Wait()
	if js, _ := st.ListJobs(ctx, 10); len(js) != 1 {
		t.Fatalf("%d jobs fired for one due schedule", len(js))
	}
}

func TestFireDueRefusesBadTargetAndDisablesNeverFiringCron(t *testing.T) {
	st := mustStore(t)
	s := newServer(t, st)
	ctx := context.Background()
	due := time.Unix(time.Now().Add(-time.Minute).Unix(), 0)
	st.CreateSchedule(ctx, &store.Schedule{
		ID: "bad", Cron: "* * * * *", Action: "crawl", Enabled: true, NextRun: due,
		Params: json.RawMessage(`{"url":"` + metadataURL + `"}`),
	})
	st.CreateSchedule(ctx, &store.Schedule{
		ID: "never", Cron: "0 0 31 2 *", Action: "crawl", Enabled: true, NextRun: due,
		Params: json.RawMessage(`{"url":"` + publicSeed + `"}`),
	})
	s.fireDue(ctx, time.Now())
	if js, _ := st.ListJobs(ctx, 10); len(js) != 0 {
		t.Fatalf("fired %d jobs: refused/never-firing schedules must not enqueue", len(js))
	}
	if sc, _ := st.GetSchedule(ctx, "never"); sc.Enabled {
		t.Fatal("never-firing schedule left enabled (would hot-loop)")
	}
}

// brokenKeys simulates a store whose key table is unreadable.
type brokenKeys struct{ store.Store }

func (brokenKeys) ListKeys(context.Context) ([]*store.APIKey, error) {
	return nil, errors.New("db down")
}

func TestAuthFailsClosedOnStoreError(t *testing.T) {
	h := newServer(t, brokenKeys{mustStore(t)}).Handler()
	code, _ := doJSON(t, h, "POST", "/scrape", `{"url":"`+publicSeed+`"}`, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("store error served unauthenticated: %d", code)
	}
}

func TestOpenServerStaysOpen(t *testing.T) {
	h := newServer(t, mustStore(t)).Handler()
	if code, _ := doJSON(t, h, "GET", "/license", "", ""); code == http.StatusUnauthorized {
		t.Fatal("server with no credentials configured demanded auth")
	}
}

func TestKeyPatchTakesEffectImmediately(t *testing.T) {
	e := newTenantEnv(t)
	key, id := e.mint(t, "k")
	if code, _ := e.do(t, "GET", "/usage", "", key); code != 200 {
		t.Fatalf("fresh key = %d", code)
	}
	if code, _ := e.do(t, "PATCH", "/keys/"+id, `{"disabled":true}`, "master"); code != 200 {
		t.Fatalf("patch = %d", code)
	}
	if code, _ := e.do(t, "GET", "/usage", "", key); code != http.StatusUnauthorized {
		t.Fatalf("disabled key still cached as valid: %d", code)
	}
	e.do(t, "PATCH", "/keys/"+id, `{"disabled":false}`, "master")
	e.do(t, "DELETE", "/keys/"+id, "", "master")
	if code, _ := e.do(t, "GET", "/usage", "", key); code != http.StatusUnauthorized {
		t.Fatalf("deleted key still valid: %d", code)
	}
}

func TestMetricsAuthAndRouteLabels(t *testing.T) {
	e := newTenantEnv(t)
	member, _ := e.mint(t, "m")
	e.do(t, "GET", "/crawl/deadbeefsecretid", "", "master")

	if code, _ := e.do(t, "GET", "/metrics", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("anonymous /metrics = %d", code)
	}
	if code, _ := e.do(t, "GET", "/metrics", "", member); code != http.StatusForbidden {
		t.Fatalf("member /metrics = %d", code)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer master")
	e.h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `route="/crawl/{id}"`) {
		t.Fatalf("admin /metrics = %d, missing route label:\n%s", rec.Code, body)
	}
	if strings.Contains(body, "deadbeefsecretid") {
		t.Fatal("raw path leaked into metrics labels")
	}
}

func TestMetricsPublicOptIn(t *testing.T) {
	h := newServerWith(t, mustStore(t), Options{APIKey: "master", MetricsPublic: true}).Handler()
	if code, _ := doJSON(t, h, "GET", "/metrics", "", ""); code != 200 {
		t.Fatalf("public metrics = %d", code)
	}
}

func TestClientIPTrustsOnlyConfiguredProxies(t *testing.T) {
	req := func(remote, xff string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	none := parseProxyTrust(nil)
	if got := none.clientIP(req("198.51.100.9:1234", "1.2.3.4")); got != "198.51.100.9" {
		t.Fatalf("spoofed XFF honoured with no trusted proxies: %s", got)
	}
	trusted := parseProxyTrust([]string{"10.0.0.0/8", "192.0.2.1"})
	if got := trusted.clientIP(req("10.1.1.1:80", "6.6.6.6, 203.0.113.7, 10.2.2.2")); got != "203.0.113.7" {
		t.Fatalf("got %s, want the first untrusted hop from the right", got)
	}
	if got := trusted.clientIP(req("198.51.100.9:80", "1.2.3.4")); got != "198.51.100.9" {
		t.Fatalf("untrusted peer's XFF honoured: %s", got)
	}
}

func TestConcurrencyLimitFollowsPatch(t *testing.T) {
	c := newConcLimits(0)
	k := &store.APIKey{ID: "k", Concurrency: 1}
	rel, ok := c.acquire(k)
	if !ok {
		t.Fatal("first acquire failed")
	}
	if _, ok := c.acquire(k); ok {
		t.Fatal("second acquire passed at limit 1")
	}
	patched := &store.APIKey{ID: "k", Concurrency: 2} // what a PATCH + cache refresh yields
	rel2, ok := c.acquire(patched)
	if !ok {
		t.Fatal("raised limit ignored")
	}
	rel()
	rel2()
	if len(c.inflight) != 0 {
		t.Fatalf("leaked counters: %v", c.inflight)
	}
}

func TestGzipWriterFlushesAndSkipsEventStream(t *testing.T) {
	var _ http.Flusher = (*gzipResponseWriter)(nil)

	rec := httptest.NewRecorder()
	g := &gzipResponseWriter{ResponseWriter: rec}
	g.Header().Set("Content-Type", "text/event-stream")
	g.Write([]byte("data: x\n\n"))
	g.Flush()
	g.Close()
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != "data: x\n\n" {
		t.Fatalf("SSE was compressed: enc=%q body=%q", rec.Header().Get("Content-Encoding"), rec.Body.String())
	}

	rec = httptest.NewRecorder()
	g = &gzipResponseWriter{ResponseWriter: rec}
	g.Header().Set("Content-Type", "application/json")
	g.Write([]byte(`{"a":1}`))
	g.Flush()
	if rec.Header().Get("Content-Encoding") != "gzip" || !rec.Flushed {
		t.Fatalf("json not gzipped/flushed: %v flushed=%v", rec.Header(), rec.Flushed)
	}
	g.Close()
}

func TestSessionNamesValidatedAndNamespaced(t *testing.T) {
	e := newTenantEnv(t)
	for _, bad := range []string{"../../etc/passwd", "a/b", "a.b", strings.Repeat("x", 65)} {
		code, _ := e.do(t, "POST", "/scrape", `{"url":"`+publicSeed+`","session":"`+bad+`"}`, "master")
		if code != http.StatusBadRequest {
			t.Errorf("session %q = %d, want 400", bad, code)
		}
		code, _ = e.do(t, "POST", "/scrape", `{"url":"`+publicSeed+`","page_session":"`+bad+`"}`, "master")
		if code != http.StatusBadRequest {
			t.Errorf("page_session %q = %d, want 400", bad, code)
		}
	}
	opts := &scrapeReq{URL: "https://x", Session: "login", PageSession: "tab"}
	a, b := opts.fetchRequest("keyA"), opts.fetchRequest("keyB")
	if a.Session == b.Session || a.PageSession == b.PageSession {
		t.Fatalf("tenants share session names: %q/%q %q/%q", a.Session, b.Session, a.PageSession, b.PageSession)
	}
}

func TestKeysetPaginationOverHTTP(t *testing.T) {
	st := mustStore(t)
	h := newServer(t, st).Handler()
	ctx := context.Background()
	st.CreateJob(ctx, &store.Job{ID: "j", Kind: "crawl"})
	for _, u := range []string{"a", "b", "c", "d", "e"} {
		st.PutPage(ctx, "j", 0, store.JobPage{URL: u})
	}
	var seen []string
	path := "/crawl/j?limit=2"
	for i := 0; i < 5 && path != ""; i++ {
		_, out := doJSON(t, h, "GET", path, "", "")
		for _, p := range out["data"].([]any) {
			seen = append(seen, p.(map[string]any)["url"].(string))
		}
		path = ""
		if c, ok := out["next_cursor"].(string); ok && len(seen) < 5 {
			path = "/crawl/j?limit=2&cursor=" + c
		}
	}
	if strings.Join(seen, "") != "abcde" {
		t.Fatalf("cursor walk = %v", seen)
	}
	if code, _ := doJSON(t, h, "GET", "/crawl/j?cursor=!!!", "", ""); code != http.StatusBadRequest {
		t.Fatalf("bad cursor = %d", code)
	}
	if _, out := doJSON(t, h, "GET", "/crawl/j?limit=2&offset=2", "", ""); out["next_offset"] == nil {
		t.Fatal("offset back-compat lost")
	}
}

func TestStoreBackedHandlersReturn503WithoutStore(t *testing.T) {
	mux := newServer(t, nil).Mux
	for _, c := range []struct{ method, path string }{
		{"GET", "/jobs"}, {"GET", "/crawl/x"}, {"GET", "/crawl/x/events"}, {"GET", "/crawl/x/errors"},
		{"POST", "/crawl/x/retry"}, {"POST", "/crawl/x/cancel"}, {"GET", "/v2/crawl/x"}, {"GET", "/v2/agent/x"},
		{"GET", "/keys"}, {"PATCH", "/keys/x"}, {"DELETE", "/keys/x"}, {"GET", "/usage"}, {"GET", "/audit"},
		{"POST", "/crawl"}, {"POST", "/batch/scrape"}, {"POST", "/v2/agent"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, strings.NewReader(`{"url":"https://x","urls":["https://x"],"prompt":"p"}`)))
		if rec.Code == http.StatusInternalServerError || rec.Code == 0 {
			t.Errorf("%s %s = %d", c.method, c.path, rec.Code)
		}
	}
}

func TestWorkerRequeuesInFlightJobOnShutdown(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	stubFetch(t, func(ctx context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return nil, ctx.Err()
	})
	st := mustStore(t)
	s := newServer(t, st)
	ctx, stop := context.WithCancel(context.Background())
	st.CreateJob(ctx, &store.Job{ID: "j", Kind: "batch", Params: json.RawMessage(`{"urls":["` + publicSeed + `"]}`)})
	s.RunWorkers(ctx, 1)

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("worker never picked the job up")
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Shutdown(shutdown); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	j, _ := st.GetJob(context.Background(), "j")
	if j.Status != store.Queued || j.Done != 0 {
		t.Fatalf("after shutdown job is %s (done=%d), want queued", j.Status, j.Done)
	}
	if pages, _ := st.Pages(context.Background(), "j", 10, 0); len(pages) != 0 {
		t.Fatalf("partial pages left behind: %d", len(pages))
	}
}

func TestMeteringPerPageInsideRunner(t *testing.T) {
	stubFetch(t, func(_ context.Context, r fetch.FetchRequest) (*fetch.Document, error) {
		return &fetch.Document{URL: r.URL, FinalURL: r.URL, Markdown: "ok"}, nil
	})
	st := mustStore(t)
	s := newServer(t, st)
	ctx := context.Background()
	st.CreateJob(ctx, &store.Job{ID: "j", OwnerID: "keyA", Kind: "batch", Params: json.RawMessage(
		`{"urls":["http://8.8.8.8/a","http://8.8.8.8/b","http://8.8.8.8/c"]}`)})
	job, _ := st.ClaimJob(ctx, time.Minute)
	s.execute(ctx, job)
	if err := s.Shutdown(ctx); err != nil { // drains the ledger
		t.Fatal(err)
	}
	var units int64
	rows, _ := st.UsageReport(ctx, "2000-01-01", "keyA")
	for _, r := range rows {
		units += r.Units
	}
	if units != 3 {
		t.Fatalf("metered %d units for a 3-page batch: %+v", units, rows)
	}
}

func TestSubmitEdgeIsNotMeteredForAsyncJobs(t *testing.T) {
	e := newTenantEnv(t)
	_, id := e.mint(t, "m")
	key, _ := e.mint(t, "m2")
	e.do(t, "POST", "/crawl", `{"url":"`+publicSeed+`"}`, key)
	if err := e.srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, _ := e.st.UsageReport(context.Background(), "2000-01-01", "")
	for _, r := range rows {
		if r.Endpoint == "/crawl" && r.Units != 0 {
			t.Fatalf("async submit billed %d units at the edge", r.Units)
		}
	}
	_ = id
}

func TestLedgerDrainsOnClose(t *testing.T) {
	st := mustStore(t)
	l := newLedger(st)
	for i := 0; i < 500; i++ {
		l.Usage("k", "/x", 1, 1)
	}
	if err := l.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.UsageReport(context.Background(), "2000-01-01", "k")
	if len(rows) != 1 || rows[0].Units != 500 || rows[0].Requests != 500 {
		t.Fatalf("rows = %+v", rows)
	}
	l.Usage("k", "/x", 1, 1) // after close: durable synchronous fallback, not a panic or a drop
	rows, _ = st.UsageReport(context.Background(), "2000-01-01", "k")
	if rows[0].Units != 501 {
		t.Fatalf("post-close write lost: %+v", rows)
	}
}

func TestWebhookSignedWithTimestampAndNeverFollowsRedirects(t *testing.T) {
	var hits, internal atomic.Int64
	var gotTS, gotSig string
	var gotBody []byte
	internalSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { internal.Add(1) }))
	defer internalSrv.Close()
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, internalSrv.URL, http.StatusFound)
		default:
			hits.Add(1)
			gotTS, gotSig = r.Header.Get("X-Webx-Timestamp"), r.Header.Get("X-Webx-Signature")
			gotBody = make([]byte, r.ContentLength)
			r.Body.Read(gotBody)
		}
	}))
	defer recv.Close()

	st := mustStore(t)
	s := newServerWith(t, st, Options{Policy: &netguard.Policy{}}) // the receiver is a loopback httptest server
	st.CreateJob(context.Background(), &store.Job{ID: "j", Kind: "crawl"})
	s.hooks.Fire(recv.URL+"/ok", "j", "s3cret")
	s.hooks.Fire(recv.URL+"/redirect", "j", "s3cret")
	if err := s.hooks.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 || internal.Load() != 0 {
		t.Fatalf("hits=%d redirect-followed=%d", hits.Load(), internal.Load())
	}
	if gotTS == "" || gotSig != sign("s3cret", gotTS, gotBody) {
		t.Fatalf("signature %q does not verify over %q.body", gotSig, gotTS)
	}
	if gotSig == sign("s3cret", "", gotBody) {
		t.Fatal("signature does not cover the timestamp")
	}
}

func TestRedactParamsHidesSecrets(t *testing.T) {
	out := string(redactParams(json.RawMessage(`{"url":"u","webhook_secret":"hunter2","options":{"cookies":"sid=1"}}`)))
	if strings.Contains(out, "hunter2") || strings.Contains(out, "sid=1") || !strings.Contains(out, `"url":"u"`) {
		t.Fatalf("redacted = %s", out)
	}
}

func TestChangeTrackReadsAndWritesSameKey(t *testing.T) {
	testconf.Set(t, index.Configure, index.Settings{DB: t.TempDir() + "/idx.db"})
	s := newServer(t, nil)
	doc := &fetch.Document{URL: "http://a/x", FinalURL: "https://a/x/", Title: "t", Markdown: "one"}
	if got := s.changeTrack(httptest.NewRequest("POST", "/scrape", nil), doc)["change_status"]; got != "new" {
		t.Fatalf("first run = %v", got)
	}
	if got := s.changeTrack(httptest.NewRequest("POST", "/scrape", nil), doc)["change_status"]; got != "same" {
		t.Fatalf("second run = %v, lookup and store keys disagree", got)
	}
}

// Regression: a member key must not read another corpus through /search —
// no collection, and the index provider is pinned to the caller's own file.
func TestSearchPinsTenantIndex(t *testing.T) {
	e := newTenantEnv(t)
	key, id := e.mint(t, "a")
	var got search.Request
	stubSearch(t, func(_ context.Context, req search.Request) *search.Response {
		got = req
		return &search.Response{}
	})
	if code, _ := e.do(t, "POST", "/search", `{"query":"q","collection":"secret"}`, key); code != http.StatusForbidden {
		t.Fatalf("member collection = %d, want 403", code)
	}
	if code, out := e.do(t, "POST", "/search", `{"query":"q"}`, key); code != 200 {
		t.Fatalf("member search = %d %v", code, out)
	}
	if want, _ := indexPath(id); got.IndexPath != want || got.Collection != "" {
		t.Fatalf("IndexPath=%q Collection=%q, want %q", got.IndexPath, got.Collection, want)
	}
	if code, _ := e.do(t, "POST", "/search", `{"query":"q","collection":"shared"}`, "master"); code != 200 {
		t.Fatalf("admin collection = %d", code)
	}
	if got.Collection != "shared" || got.IndexPath != "" {
		t.Fatalf("admin: Collection=%q IndexPath=%q", got.Collection, got.IndexPath)
	}
}
