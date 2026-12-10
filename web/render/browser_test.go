package render

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain reaps any browser the integration tests launched.
func TestMain(m *testing.M) {
	code := m.Run()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	_ = Shutdown(ctx)
	cancel()
	os.Exit(code)
}

// needChrome skips when no local Chrome can be launched without a download.
func needChrome(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	if os.Getenv("WEBX_RENDER_URL") != "" || os.Getenv("WEBX_CDP_URL") != "" {
		t.Skip("render env points elsewhere")
	}
	if !chromeAvailable() {
		t.Skip("no local Chrome (set WEBX_CHROME_BIN)")
	}
}

func render(t *testing.T, req Request) *Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	res, err := Render(ctx, req)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return res
}

func TestChromeRendersJavaScript(t *testing.T) {
	needChrome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><div id=o>pending</div><script>document.getElementById('o').textContent='rendered by js'</script></body></html>`)
	}))
	defer srv.Close()

	res := render(t, Request{URL: srv.URL, WaitFor: "#o"})
	if !strings.Contains(string(res.HTML), "rendered by js") || res.Engine != "chrome" {
		t.Fatalf("engine=%s html=%s", res.Engine, res.HTML)
	}
}

func TestChromeScrollAndActionsHaveDeadlines(t *testing.T) {
	needChrome(t)
	// A page that polls forever never reaches network-idle; the capped
	// settle wait must keep the render well inside its budget.
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/poll" {
			hits.Add(1)
			fmt.Fprint(w, "ok")
			return
		}
		fmt.Fprint(w, `<html><body style="height:5000px"><script>setInterval(()=>fetch('/poll'),50)</script></body></html>`)
	}))
	defer srv.Close()

	start := time.Now()
	res := render(t, Request{
		URL: srv.URL, Scrolls: 2, Timeout: 20 * time.Second,
		Actions: []Action{{Op: "sleep", Arg: "100"}, {Op: "scroll"}, {Op: "eval", Arg: "document.body.scrollHeight"}},
	})
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("polling page burned the budget: %v", took)
	}
	if len(res.ActionReturns) != 1 || hits.Load() == 0 {
		t.Fatalf("returns=%v hits=%d", res.ActionReturns, hits.Load())
	}
}

func TestChromeOverallDeadline(t *testing.T) {
	needChrome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // never answers
	}))
	defer srv.Close()

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	_, err := Render(ctx, Request{URL: srv.URL, WaitFor: "#never", Timeout: 2 * time.Second})
	if err == nil {
		t.Fatal("want a timeout error")
	}
	if took := time.Since(start); took > 12*time.Second {
		t.Fatalf("deadline not enforced: %v", took)
	}
}

func TestChromeCallerCancellationAborts(t *testing.T) {
	needChrome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(500 * time.Millisecond); cancel() }()
	start := time.Now()
	if _, err := Render(ctx, Request{URL: srv.URL, WaitFor: "#never", Timeout: 30 * time.Second}); err == nil {
		t.Fatal("want cancellation error")
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("caller cancellation ignored")
	}
}

// The SSRF hook must vet the main document, subresources and redirects.
func TestChromeAllowURLBlocksSubrequestsAndRedirects(t *testing.T) {
	needChrome(t)
	var secretHits atomic.Int64
	secret := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secretHits.Add(1)
		fmt.Fprint(w, "SECRET")
	}))
	defer secret.Close()
	secretHost := strings.TrimPrefix(secret.URL, "http://")

	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir":
			http.Redirect(w, r, secret.URL+"/redirected", http.StatusFound)
		default:
			fmt.Fprintf(w, `<html><body><div id=x></div>
<img src="%[1]s/img.png"><iframe src="%[1]s/frame"></iframe>
<script>
fetch('%[1]s/xhr').then(r=>r.text()).then(t=>{document.getElementById('x').textContent='leaked:'+t}).catch(e=>{document.getElementById('x').textContent='blocked'});
try { new WebSocket('ws://%[2]s/ws'); document.title='ws-open' } catch (e) { document.title='ws-blocked' }
</script></body></html>`, secret.URL, secretHost)
		}
	}))
	defer public.Close()

	var seen atomic.Int64
	policy := func(_ context.Context, raw string) error {
		seen.Add(1)
		if strings.Contains(raw, secretHost) {
			return errors.New("internal address")
		}
		return nil
	}

	res := render(t, Request{URL: public.URL, Timeout: 20 * time.Second, AllowURL: policy})
	html := string(res.HTML)
	if strings.Contains(html, "leaked:SECRET") || secretHits.Load() != 0 {
		t.Fatalf("blocked host was reached (%d hits): %s", secretHits.Load(), html)
	}
	if !strings.Contains(html, "blocked") || !strings.Contains(html, "ws-blocked") {
		t.Fatalf("expected blocked fetch and disabled websocket: %s", html)
	}
	if seen.Load() == 0 {
		t.Fatal("policy never consulted")
	}

	// A redirect into the blocked range is stopped at the hop.
	_, err := Render(context.Background(), Request{URL: public.URL + "/redir", Timeout: 10 * time.Second, AllowURL: policy})
	if secretHits.Load() != 0 {
		t.Fatalf("redirect reached the internal host (err=%v)", err)
	}

	// The initial URL itself is refused up front with a clean error.
	if _, err := Render(context.Background(), Request{URL: secret.URL, AllowURL: policy}); err == nil || secretHits.Load() != 0 {
		t.Fatalf("direct internal URL must be refused, err=%v hits=%d", err, secretHits.Load())
	}
}

func TestChromeBlockMediaAndTrackers(t *testing.T) {
	needChrome(t)
	var imgHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".png") {
			imgHits.Add(1)
			return
		}
		fmt.Fprint(w, `<html><body><img src="/a.png"><p id=t>text</p></body></html>`)
	}))
	defer srv.Close()
	res := render(t, Request{URL: srv.URL, BlockMedia: true, BlockTrackers: true})
	if !strings.Contains(string(res.HTML), "text") || imgHits.Load() != 0 {
		t.Fatalf("media not blocked (hits=%d)", imgHits.Load())
	}
}

func TestChromeHostOnlyCookieIsSentAndHarvested(t *testing.T) {
	needChrome(t)
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("sid"); err == nil {
			got.Store(c.Value)
		}
		fmt.Fprint(w, "<html><body>hi</body></html>")
	}))
	defer srv.Close()
	res := render(t, Request{URL: srv.URL, Cookies: []*http.Cookie{{Name: "sid", Value: "abc", Path: "/"}}})
	if v, _ := got.Load().(string); v != "abc" {
		t.Fatalf("host-only cookie not sent, warnings=%v", res.Warnings)
	}
	var found bool
	for _, c := range HarvestCookies(res) {
		found = found || (c.Name == "sid" && c.Value == "abc")
	}
	if !found {
		t.Fatalf("cookie not harvested: %+v", res.Cookies)
	}
}

func TestChromePageSessionLifecycle(t *testing.T) {
	needChrome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><button id=b onclick="this.textContent='cl'+'icked'">go</button></body></html>`)
	}))
	defer srv.Close()
	const name = "tenant-a:flow"
	defer ClosePageSession(name)

	render(t, Request{URL: srv.URL, PageSession: name})
	// Re-render with no URL: acts on the live tab, state preserved.
	res := render(t, Request{PageSession: name, Actions: []Action{{Op: "click", Arg: "#b"}}})
	if !strings.Contains(string(res.HTML), "clicked") {
		t.Fatalf("session state lost: %s", res.HTML)
	}
	// A differently named session is a different tab.
	other := render(t, Request{URL: srv.URL, PageSession: "tenant-b:flow"})
	defer ClosePageSession("tenant-b:flow")
	if strings.Contains(string(other.HTML), "clicked") {
		t.Fatal("sessions leaked state across names")
	}
}

func TestChromeConcurrentRendersShareOneBrowser(t *testing.T) {
	needChrome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html><body>ok</body></html>")
	}))
	defer srv.Close()
	errs := make(chan error, 6)
	for i := 0; i < cap(errs); i++ {
		go func() {
			_, err := Render(context.Background(), Request{URL: srv.URL, Timeout: 30 * time.Second})
			errs <- err
		}()
	}
	for i := 0; i < cap(errs); i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := getRuntime().browsers.size(); n > getRuntime().cfg.browsers {
		t.Fatalf("pool holds %d browsers, cap %d", n, getRuntime().cfg.browsers)
	}
}

func TestLightpandaRenders(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	if _, ok := lightpandaBinary(); !ok {
		t.Skip("lightpanda not installed")
	}
	t.Setenv("WEBX_LIGHTPANDA_URL", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><p>hello light</p></body></html>`)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Render(ctx, Request{URL: srv.URL, Engine: "light", Timeout: 20 * time.Second})
	if err != nil {
		t.Skipf("lightpanda unusable here: %v", err) // fidelity varies by release
	}
	if res.Engine != "lightpanda" || !strings.Contains(string(res.HTML), "hello light") {
		t.Fatalf("engine=%s html=%s", res.Engine, res.HTML)
	}
}
