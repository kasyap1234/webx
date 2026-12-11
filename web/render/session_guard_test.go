package render

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGuardConfigureRetargetsFiltersAndKeepsPolicy(t *testing.T) {
	deny := func(context.Context, string) error { return errors.New("no") }
	g := newGuard(Request{BlockTrackers: true, AllowURL: deny})
	g.verdicts["http://x.test/"] = nil
	g.configure(Request{BlockMedia: true})
	if g.blockTrackers || !g.blockMedia {
		t.Fatalf("filters must follow the new request: %+v", g)
	}
	if !g.enforcing() {
		t.Fatal("a nil AllowURL must not drop the installed policy")
	}
	if len(g.verdicts) != 0 {
		t.Fatal("verdicts must not outlive a render")
	}
	g.configure(Request{})
	if g.blockMedia || !g.enforcing() {
		t.Fatal("zero request resets filters but keeps the policy")
	}
}

func TestCloseSessionStopsGuardOnce(t *testing.T) {
	var stops atomic.Int32
	s := &pageSession{}
	s.setGuard(newGuard(Request{AllowURL: func(context.Context, string) error { return nil }}), func() { stops.Add(1) })
	closeSession(context.Background(), s)
	closeSession(context.Background(), s)
	if stops.Load() != 1 {
		t.Fatalf("guard stopped %d times, want exactly 1", stops.Load())
	}
}

func TestVetURLSkipsLocalSchemes(t *testing.T) {
	deny := func(context.Context, string) error { return errors.New("no") }
	for _, u := range []string{"", "about:blank", "data:text/html,hi", "blob:https://x/1"} {
		if err := vetURL(context.Background(), deny, u); err != nil {
			t.Errorf("%q should not need a policy decision: %v", u, err)
		}
	}
	for _, u := range []string{"http://internal.test/", "chrome-error://chromewebdata/", "://bad"} {
		if err := vetURL(context.Background(), deny, u); err == nil {
			t.Errorf("%q must go to the policy and be refused", u)
		}
	}
}

// A session tab keeps its interceptor between renders: the page's own timers
// must not reach a blocked host after the render that created it has ended.
func TestChromeSessionGuardPersistsBetweenRenders(t *testing.T) {
	needChrome(t)
	var secretHits atomic.Int64
	secret := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secretHits.Add(1)
		fmt.Fprint(w, "SECRET")
	}))
	defer secret.Close()
	secretHost := strings.TrimPrefix(secret.URL, "http://")
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<html><body>ok<script>setInterval(()=>fetch('%s/tick').catch(()=>{}),100)</script></body></html>`, secret.URL)
	}))
	defer public.Close()
	policy := func(_ context.Context, raw string) error {
		if strings.Contains(raw, secretHost) {
			return errors.New("internal address")
		}
		return nil
	}
	const name = "guard:between"
	defer ClosePageSession(name)

	render(t, Request{URL: public.URL, PageSession: name, AllowURL: policy, Timeout: 20 * time.Second})
	time.Sleep(700 * time.Millisecond) // timers keep firing with no render in flight
	if n := secretHits.Load(); n != 0 {
		t.Fatalf("idle session tab reached the blocked host %d times", n)
	}
}

// Acting on a live session tab re-checks its current URL, and a tab left on a
// refused page is blanked when the render ends.
func TestChromeSessionRefusesAndBlanksBlockedPage(t *testing.T) {
	needChrome(t)
	secret := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html><body>SECRET</body></html>")
	}))
	defer secret.Close()
	secretHost := strings.TrimPrefix(secret.URL, "http://")
	policy := func(_ context.Context, raw string) error {
		if strings.Contains(raw, secretHost) {
			return errors.New("internal address")
		}
		return nil
	}
	const name = "guard:blank"
	defer ClosePageSession(name)

	// Land the tab on the "internal" page with no policy in force.
	render(t, Request{URL: secret.URL, PageSession: name})

	// A policy-carrying render that only acts on the live tab must refuse.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Render(ctx, Request{PageSession: name, AllowURL: policy, Timeout: 20 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("acting on a blocked page must be refused, got res=%v err=%v", res != nil, err)
	}
	if res != nil && strings.Contains(string(res.HTML), "SECRET") {
		t.Fatal("blocked page content was captured")
	}

	// The refusing render blanked the tab: the next one sees about:blank.
	res = render(t, Request{PageSession: name, AllowURL: policy, Timeout: 20 * time.Second})
	if strings.Contains(string(res.HTML), "SECRET") {
		t.Fatalf("tab still holds the refused page: %s", res.HTML)
	}
}
