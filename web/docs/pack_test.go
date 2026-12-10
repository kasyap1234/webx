package docs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// docPage renders an article-style HTML page the extractor keeps.
func docPage(title string, sections map[string]string, links ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<html><head><title>%s</title></head><body><nav>menu</nav><main><article><h1>%s</h1>", title, title)
	for h, text := range sections {
		fmt.Fprintf(&b, "<h2>%s</h2><p>%s</p><p>%s</p>", h, text, text)
	}
	for _, l := range links {
		fmt.Fprintf(&b, `<p><a href="%s">%s</a></p>`, l, l)
	}
	b.WriteString("</article></main></body></html>")
	return b.String()
}

const filler = "This documentation paragraph explains the behavior in enough detail for the extractor to treat it as real article content rather than navigation chrome. "

// newDocsSite serves a small offline docs tree: /docs/ (in scope, linking in
// and out of scope), /docs/hooks, /docs/api, a robots-disallowed page, and
// an out-of-scope /blog page.
func newDocsSite(t *testing.T) *httptest.Server {
	t.Helper()
	pages := map[string]string{
		"/docs/": docPage("Docs home", map[string]string{"Overview": filler + "Start with hooks and the api reference."},
			"/docs/hooks", "/docs/api", "/docs/private/keys", "/blog/secret"),
		"/docs/hooks": docPage("Hooks", map[string]string{
			"useEffect cleanup": filler + "Return a cleanup function from useEffect to unsubscribe when the component unmounts.",
			"useState":          filler + "Call useState to add local state to a function component.",
		}),
		"/docs/api": docPage("API reference", map[string]string{
			"createRoot": filler + "createRoot lets you render components into a browser DOM node.",
		}),
		"/docs/private/keys": docPage("Private", map[string]string{"Keys": filler + "zebra-credential-xyz"}),
		"/blog/secret":       docPage("Blog", map[string]string{"Post": filler + "quokka-outofscope-xyz"}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "User-agent: *\nDisallow: /docs/private\n")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func testBuildOpts() BuildOptions {
	return BuildOptions{RatePerSec: 200, Concurrency: 2, Timeout: 10 * time.Second, Limit: 20}
}

func buildDemo(t *testing.T, store Store, site *httptest.Server, version string) *Manifest {
	t.Helper()
	m, err := store.Build(context.Background(), &Source{
		Lib: "demo", Version: version, Ecosystem: NPM, Kind: "registry", Roots: []string{site.URL + "/docs/"},
	}, testBuildOpts())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return m
}

func TestBuildAndSearchOffline(t *testing.T) {
	t.Setenv("WEBX_EMBED_MODEL", "") // lexical-only, no network
	store := Store{Dir: t.TempDir()}
	site := newDocsSite(t)
	m := buildDemo(t, store, site, "1.2.3")

	if m.Pages != 3 { // home, hooks, api — private (robots) and blog (scope) excluded
		t.Errorf("pages = %d, want 3", m.Pages)
	}
	sum, size, err := fileSHA256(store.DBPath(NPM, "demo", "1.2.3"))
	if err != nil || sum != m.SHA256 || size != m.Bytes || m.Embedded {
		t.Errorf("manifest integrity: sum=%v size=%d/%d embedded=%v err=%v", sum == m.SHA256, size, m.Bytes, m.Embedded, err)
	}
	if left, _ := filepath.Glob(filepath.Join(store.Dir, NPM, "demo", "*.building*")); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
	if listed, _ := store.List(); len(listed) != 1 || listed[0].Lib != "demo" {
		t.Errorf("List = %+v", listed)
	}

	ctx := context.Background()
	res, err := store.Search(ctx, SearchOptions{Query: "useEffect cleanup function"})
	if err != nil || len(res) == 0 {
		t.Fatalf("search: %v %v", res, err)
	}
	top := res[0]
	if top.Lib != "demo" || top.Version != "1.2.3" || !strings.HasSuffix(top.URL, "/docs/hooks") ||
		!strings.Contains(top.HeadingPath, "useEffect") || !strings.Contains(top.Text, "cleanup function") || top.EstTokens == 0 {
		t.Errorf("top result = %+v", top)
	}
	for _, q := range []string{"zebra-credential-xyz", "quokka-outofscope-xyz"} {
		if res, _ := store.Search(ctx, SearchOptions{Query: q}); len(res) != 0 {
			t.Errorf("%q leaked out of scope/robots: %+v", q, res)
		}
	}

	// Token budget: the best passage is kept but truncated to fit.
	small, err := store.Search(ctx, SearchOptions{Query: "useEffect cleanup", MaxTokens: 10})
	if err != nil || len(small) != 1 || small[0].EstTokens > 12 {
		t.Errorf("budgeted search = %+v, %v", small, err)
	}
	// Lib / version filters.
	if res, _ := store.Search(ctx, SearchOptions{Query: "useState", Lib: "demo", Version: "1"}); len(res) == 0 {
		t.Error("lib+version prefix filter found nothing")
	}
	if res, _ := store.Search(ctx, SearchOptions{Query: "useState", Lib: "other"}); len(res) != 0 {
		t.Error("lib filter ignored")
	}
	if res, _ := store.Search(ctx, SearchOptions{Query: "useState", Version: "2"}); len(res) != 0 {
		t.Error("version filter ignored")
	}

	n, err := store.Remove(Spec{Lib: "demo"})
	if err != nil || n != 1 || store.Has(NPM, "demo", "1.2.3") {
		t.Errorf("Remove = %d, %v", n, err)
	}
}

func TestSearchPrefersNewestVersion(t *testing.T) {
	t.Setenv("WEBX_EMBED_MODEL", "")
	store := Store{Dir: t.TempDir()}
	site := newDocsSite(t)
	buildDemo(t, store, site, "1.9.0")
	buildDemo(t, store, site, "1.10.0")
	res, err := store.Search(context.Background(), SearchOptions{Query: "createRoot"})
	if err != nil || len(res) != 1 || res[0].Version != "1.10.0" {
		t.Errorf("want only 1.10.0 (numeric ordering), got %+v %v", res, err)
	}
}

func TestBuildFailsWithoutPages(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	site := newDocsSite(t)
	_, err := store.Build(context.Background(), &Source{Lib: "x", Version: "1", Ecosystem: NPM, Roots: []string{site.URL + "/missing/"}}, testBuildOpts())
	if err == nil {
		t.Fatal("expected error when nothing is indexed")
	}
	if listed, _ := store.List(); len(listed) != 0 {
		t.Errorf("failed build installed a pack: %+v", listed)
	}
}

// packServer publishes store's packs as a release-style index + assets.
// tamper(file) may rewrite bytes served for an asset.
func packServer(t *testing.T, packs []Manifest, from Store, tamper func([]byte) []byte) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var indexGets atomic.Int64
	idx := RemoteIndex{GeneratedAt: time.Now()}
	for _, m := range packs {
		idx.Packs = append(idx.Packs, IndexEntry{Manifest: m, File: AssetName(m.Ecosystem, m.Lib, m.Version)})
	}
	body, _ := json.Marshal(idx)
	etag := `"v1"`
	mux := http.NewServeMux()
	mux.HandleFunc("/index.json", func(w http.ResponseWriter, r *http.Request) {
		indexGets.Add(1)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Write(body)
	})
	for _, m := range packs {
		mux.HandleFunc("/"+AssetName(m.Ecosystem, m.Lib, m.Version), func(w http.ResponseWriter, r *http.Request) {
			b, err := os.ReadFile(from.DBPath(m.Ecosystem, m.Lib, m.Version))
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if tamper != nil {
				b = tamper(b)
			}
			w.Write(b)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &indexGets
}

func TestPullVerifiesChecksum(t *testing.T) {
	t.Setenv("WEBX_EMBED_MODEL", "")
	src := Store{Dir: t.TempDir()}
	m := buildDemo(t, src, newDocsSite(t), "1.2.3")

	t.Run("good", func(t *testing.T) {
		srv, indexGets := packServer(t, []Manifest{*m}, src, nil)
		dst := Store{Dir: t.TempDir()}
		p := &Puller{HTTP: srv.Client(), BaseURL: srv.URL, Store: dst}

		got, updated, err := p.Pull(context.Background(), Spec{Lib: "demo", Version: "1"}) // prefix resolves
		if err != nil || !updated || got.Version != "1.2.3" || !dst.Has(NPM, "demo", "1.2.3") {
			t.Fatalf("pull = %+v %v %v", got, updated, err)
		}
		if res, err := dst.Search(context.Background(), SearchOptions{Query: "createRoot"}); err != nil || len(res) == 0 {
			t.Errorf("pulled pack not searchable: %v %v", res, err)
		}
		// Second pull: same bytes already installed, index revalidated by ETag.
		if _, updated, err := p.Pull(context.Background(), Spec{Lib: "demo"}); err != nil || updated {
			t.Errorf("repeat pull: updated=%v err=%v", updated, err)
		}
		if indexGets.Load() != 2 {
			t.Errorf("index GETs = %d", indexGets.Load())
		}
	})

	t.Run("tampered", func(t *testing.T) {
		srv, _ := packServer(t, []Manifest{*m}, src, func(b []byte) []byte {
			b = append([]byte{}, b...)
			b[len(b)/2] ^= 0xff
			return b
		})
		dst := Store{Dir: t.TempDir()}
		p := &Puller{HTTP: srv.Client(), BaseURL: srv.URL, Store: dst}
		_, _, err := p.Pull(context.Background(), Spec{Lib: "demo", Version: "1.2.3"})
		if !errors.Is(err, ErrChecksum) {
			t.Fatalf("err = %v, want ErrChecksum", err)
		}
		if dst.Has(NPM, "demo", "1.2.3") {
			t.Error("tampered pack was installed")
		}
		if left, _ := filepath.Glob(filepath.Join(dst.Dir, ".pull-*")); len(left) != 0 {
			t.Errorf("temp download left behind: %v", left)
		}
	})

	t.Run("missing", func(t *testing.T) {
		srv, _ := packServer(t, []Manifest{*m}, src, nil)
		p := &Puller{HTTP: srv.Client(), BaseURL: srv.URL, Store: Store{Dir: t.TempDir()}}
		if _, _, err := p.Pull(context.Background(), Spec{Lib: "nope"}); !errors.Is(err, ErrNotAvailable) {
			t.Errorf("err = %v, want ErrNotAvailable", err)
		}
		p.BaseURL = srv.URL + "/does-not-exist"
		if _, _, err := p.Pull(context.Background(), Spec{Lib: "demo"}); !errors.Is(err, ErrNotAvailable) {
			t.Errorf("dead index: %v", err)
		}
	})
}

func TestSyncPullsThenBuildsThenCaches(t *testing.T) {
	t.Setenv("WEBX_EMBED_MODEL", "")
	site := newDocsSite(t)
	published := Store{Dir: t.TempDir()}
	m := buildDemo(t, published, site, "1.2.3")
	srv, _ := packServer(t, []Manifest{*m}, published, nil)

	// A registry that knows "built" and points its homepage at the offline docs site.
	reg := http.NewServeMux()
	reg.HandleFunc("/built/4.5.6", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"version":"4.5.6","homepage":%q}`, site.URL+"/docs/")
	})
	regSrv := httptest.NewServer(reg)
	t.Cleanup(regSrv.Close)

	local := Store{Dir: t.TempDir()}
	sy := &Syncer{
		Store:    local,
		Resolver: &Resolver{HTTP: regSrv.Client(), Endpoints: Endpoints{NPM: regSrv.URL, RawGitHub: regSrv.URL}},
		Puller:   &Puller{HTTP: srv.Client(), BaseURL: srv.URL, Store: local},
		Build:    testBuildOpts(), Concurrency: 2,
	}
	deps := []Dep{
		{Name: "demo", Version: "1.2.3", Ecosystem: NPM, Exact: true},
		{Name: "built", Version: "4.5.6", Ecosystem: NPM, Exact: true},
		{Name: "ghost", Version: "0.0.1", Ecosystem: NPM, Exact: true},
	}
	status := func(rs []SyncResult) string {
		var s []string
		for _, r := range rs {
			s = append(s, r.Dep.Name+"="+r.Status)
		}
		return strings.Join(s, " ")
	}
	if got := status(sy.Sync(context.Background(), deps)); got != "demo=pulled built=built ghost=failed" {
		t.Errorf("first sync: %s", got)
	}
	if got := status(sy.Sync(context.Background(), deps[:2])); got != "demo=cached built=cached" {
		t.Errorf("second sync: %s", got)
	}
}

func TestStoreRejectsPathTraversal(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	h := sha256.Sum256([]byte("x"))
	tmp := filepath.Join(store.Dir, "t.db")
	os.WriteFile(tmp, []byte("x"), 0o644)
	err := store.install(tmp, Manifest{Lib: "..", Version: "1", Ecosystem: NPM, SHA256: hex.EncodeToString(h[:])})
	if err == nil {
		t.Error("install accepted a traversal name")
	}
	if got := store.DBPath(NPM, "../../etc", "1"); !strings.HasPrefix(got, store.Dir) || strings.Contains(strings.TrimPrefix(got, store.Dir), "..") && strings.Contains(got, "/../") {
		t.Errorf("DBPath escaped the store: %s", got)
	}
}
