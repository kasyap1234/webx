package docs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kasyap1234/webx/internal/testconf"
	"github.com/kasyap1234/webx/web/index"
)

// Searching a pack must never change its bytes, even with an embed model
// configured and its endpoint down; a changed pack breaks its sha256 and
// forces a re-download on every pull.
func TestSearchLeavesPackUntouched(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	m := buildDemo(t, store, newDocsSite(t), "1.0.0")
	path := store.DBPath(m.Ecosystem, m.Lib, m.Version)
	before, _, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}

	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	testconf.Set(t, index.Configure, index.Settings{EmbedModel: "stub", EmbedBase: dead.URL})

	start := time.Now()
	if _, err := store.Search(context.Background(), SearchOptions{Query: "createRoot"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("search took %v with the embed endpoint down", d)
	}
	after, _, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	if before != after || before != m.SHA256 {
		t.Fatalf("pack sha256 changed by a search: built %s, before %s, after %s", m.SHA256, before, after)
	}
}

func TestMinVersionUpperBoundOnly(t *testing.T) {
	for _, spec := range []string{"<3", "< 3.0", "<2.0.0", "!=1.4"} {
		if v, exact := minVersion(spec); v != "" || exact {
			t.Errorf("minVersion(%q) = %q,%v; an excluded bound must not resolve", spec, v, exact)
		}
	}
	if v, _ := minVersion("<3, >=2.1"); v != "2.1" {
		t.Errorf("lower bound after an upper bound: got %q", v)
	}
}

func TestSafeNameInjective(t *testing.T) {
	names := []string{
		"a/b", "a__b", "a_/b", "a/_b", "a_", "_a", "a%5Fb", "a_b", "a\\b", "a%5Cb",
		"a:b", "a%3Ab", "a_:b", "@types/node", "@types__node", "x___y", "x/_/y", "x__/y",
		"100%", "%25", "a/b/c", "a__b__c", "a/b__c", "a__b/c",
	}
	seen := map[string]string{}
	for _, n := range names {
		got := safeName(n)
		if strings.ContainsAny(got, `/\`) || got == "." || got == ".." {
			t.Errorf("safeName(%q) = %q is not a single safe path element", n, got)
		}
		if prev, dup := seen[got]; dup {
			t.Errorf("safeName collision: %q and %q both -> %q", prev, n, got)
		}
		seen[got] = n
	}
	if got := safeName("@types/node"); got != "@types__node" {
		t.Errorf("common names must keep their layout, got %q", got)
	}
	if got := safeName("../../etc"); strings.Contains(got, "/") {
		t.Errorf("traversal survived: %q", got)
	}
}

func TestPullInstalledCheckIgnoresShaCase(t *testing.T) {
	src := Store{Dir: t.TempDir()}
	m := buildDemo(t, src, newDocsSite(t), "1.2.3")
	upper := *m
	upper.SHA256 = strings.ToUpper(m.SHA256)
	srv, _ := packServer(t, []Manifest{upper}, src, nil)
	dst := Store{Dir: t.TempDir()}
	p := &Puller{HTTP: srv.Client(), BaseURL: srv.URL, Store: dst}
	if _, updated, err := p.Pull(context.Background(), Spec{Lib: "demo"}); err != nil || !updated {
		t.Fatalf("first pull: updated=%v err=%v", updated, err)
	}
	if _, updated, err := p.Pull(context.Background(), Spec{Lib: "demo"}); err != nil || updated {
		t.Fatalf("second pull re-downloaded an identical pack: updated=%v err=%v", updated, err)
	}
}

func TestNormalizeScoresAndMergeOrder(t *testing.T) {
	rs := []Result{{Score: 8}, {Score: 4}, {Score: 0}}
	normalizeScores(rs)
	if rs[0].Score != 1 || rs[1].Score != 0.5 || rs[2].Score != 0 {
		t.Fatalf("normalized = %+v", rs)
	}
	rs = []Result{{Score: 0}, {Score: 0}}
	normalizeScores(rs)
	if !(rs[0].Score > rs[1].Score) {
		t.Fatalf("zero scores must fall back to rank order: %+v", rs)
	}

	// Two packs with identical content tie on every score; the merge must
	// order them deterministically (by library), not by goroutine timing.
	store := Store{Dir: t.TempDir()}
	site := newDocsSite(t)
	for _, lib := range []string{"zeta", "alpha"} {
		if _, err := store.Build(context.Background(), &Source{
			Lib: lib, Version: "1.0.0", Ecosystem: NPM, Kind: "registry", Roots: []string{site.URL + "/docs/"},
		}, testBuildOpts()); err != nil {
			t.Fatal(err)
		}
	}
	for range 5 {
		res, err := store.Search(context.Background(), SearchOptions{Query: "createRoot", K: 4, MaxTokens: 100000})
		if err != nil || len(res) < 2 {
			t.Fatalf("search = %+v, %v", res, err)
		}
		if res[0].Lib != "alpha" || res[0].Score != 1 {
			t.Fatalf("tie not broken by lib: %+v", res)
		}
	}
}
