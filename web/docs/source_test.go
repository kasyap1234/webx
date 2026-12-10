package docs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// registryMock serves every registry endpoint from one httptest server and
// counts GETs so cache behavior is observable.
type registryMock struct {
	srv  *httptest.Server
	gets atomic.Int64
	rtd  map[string]bool // RTD paths that answer 200
}

func newRegistryMock(t *testing.T) (*registryMock, *Resolver) {
	t.Helper()
	m := &registryMock{rtd: map[string]bool{}}
	mux := http.NewServeMux()
	json := func(path, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				m.gets.Add(1)
			}
			fmt.Fprint(w, body)
		})
	}
	json("/npm/demo/1.2.3", `{"version":"1.2.3","homepage":"https://demo.example.dev/guide","repository":{"type":"git","url":"git+https://github.com/acme/demo.git"},"gitHead":"abc123"}`)
	json("/npm/demo/latest", `{"version":"1.2.3","homepage":"https://github.com/acme/demo#readme","repository":"github:acme/demo"}`)
	json("/npm/@scope%2Fpkg/2.0.0", `{"version":"2.0.0","repository":"github:acme/pkg"}`)
	json("/pypi/pypi/requests/json", `{"info":{"version":"2.32.3","project_urls":{"Documentation":"https://requests.readthedocs.io","Source":"https://github.com/psf/requests"}}}`)
	json("/pypi/pypi/requests/2.0.0/json", `{"info":{"version":"2.0.0","project_urls":{"docs":"https://requests.readthedocs.io/en/latest/"},"home_page":"https://github.com/psf/requests"}}`)
	json("/crates/api/v1/crates/my-crate", `{"crate":{"max_stable_version":"0.4.1","newest_version":"0.5.0-rc.1","documentation":"https://docs.rs/my-crate","repository":"https://github.com/acme/my-crate"}}`)
	json("/goproxy/github.com/!big!corp/lib/@latest", `{"Version":"v1.9.0"}`)
	mux.HandleFunc("/raw/", func(w http.ResponseWriter, r *http.Request) { // README probes
		switch r.URL.Path {
		case "/raw/acme/demo/abc123/README.md", "/raw/acme/pkg/v2.0.0/README.md", "/raw/psf/requests/v2.32.3/README.md",
			"/raw/acme/my-crate/0.4.1/README.md", "/raw/BigCorp/lib/v1.9.0/README.md":
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/rtd/", func(w http.ResponseWriter, r *http.Request) { // rewritten readthedocs probes
		if !m.rtd[r.URL.Path] {
			http.NotFound(w, r)
		}
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)

	u := m.srv.URL
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		orig := r
		if r.URL.Host == "requests.readthedocs.io" { // reroute the one real-world host the resolver builds itself
			r = r.Clone(r.Context())
			r.URL.Scheme, r.URL.Host, r.URL.Path = "http", m.srv.Listener.Addr().String(), "/rtd"+r.URL.Path
		}
		resp, err := http.DefaultTransport.RoundTrip(r)
		if resp != nil {
			resp.Request = orig // callers see the URL they asked for, not the test rewrite
		}
		return resp, err
	})}
	return m, &Resolver{
		HTTP: hc, Cache: NewCache(t.TempDir()),
		Endpoints: Endpoints{
			NPM: u + "/npm", PyPI: u + "/pypi", Crates: u + "/crates", GoProxy: u + "/goproxy",
			PkgGoDev: "https://pkg.go.dev", DocsRS: "https://docs.rs", RawGitHub: u + "/raw",
		},
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestResolveSources(t *testing.T) {
	m, r := newRegistryMock(t)
	m.rtd["/rtd/en/stable/"] = true
	ctx := context.Background()

	for _, tc := range []struct {
		name, eco, lib, ver string
		wantVer             string
		wantRoots, wantPage []string
		wantKind            string
	}{
		{"npm homepage + gitHead README", NPM, "demo", "1.2.3", "1.2.3",
			[]string{"https://demo.example.dev/guide"}, []string{m.srv.URL + "/raw/acme/demo/abc123/README.md"}, "registry"},
		{"npm latest, github homepage is not a docs root", NPM, "demo", "", "1.2.3", nil, nil, "registry"},
		{"npm scoped, v-tag README", NPM, "@scope/pkg", "2.0.0", "2.0.0", nil,
			[]string{m.srv.URL + "/raw/acme/pkg/v2.0.0/README.md"}, "registry"},
		{"pypi latest -> RTD falls back to stable", PyPI, "requests", "", "2.32.3",
			[]string{"https://requests.readthedocs.io/en/stable/"}, []string{m.srv.URL + "/raw/psf/requests/v2.32.3/README.md"}, "registry"},
		{"crates latest stable -> docs.rs", Crate, "my-crate", "", "0.4.1",
			[]string{"https://docs.rs/my-crate/0.4.1/my_crate/"}, []string{m.srv.URL + "/raw/acme/my-crate/0.4.1/README.md"}, "registry"},
		{"go latest, case-escaped proxy path", Go, "github.com/BigCorp/lib", "", "v1.9.0",
			[]string{"https://pkg.go.dev/github.com/BigCorp/lib@v1.9.0"}, []string{m.srv.URL + "/raw/BigCorp/lib/v1.9.0/README.md"}, "registry"},
		{"override template, registry skipped for stdlib", PyPI, "python", "3.12.4", "3.12.4",
			[]string{"https://docs.python.org/3.12/library/", "https://docs.python.org/3.12/reference/"}, nil, "override"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// "latest" lookups for the pypi RTD case need the stable slug only.
			src, err := r.Resolve(ctx, tc.eco, tc.lib, tc.ver)
			if tc.wantRoots == nil && tc.wantPage == nil {
				if err == nil {
					t.Fatalf("expected no-source error, got %+v", src)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if src.Version != tc.wantVer || src.Kind != tc.wantKind {
				t.Errorf("version/kind = %s/%s want %s/%s", src.Version, src.Kind, tc.wantVer, tc.wantKind)
			}
			if !slices.Equal(src.Roots, tc.wantRoots) {
				t.Errorf("roots = %q want %q", src.Roots, tc.wantRoots)
			}
			if !slices.Equal(src.Pages, tc.wantPage) {
				t.Errorf("pages = %q want %q", src.Pages, tc.wantPage)
			}
		})
	}
}

func TestResolveSourceDetails(t *testing.T) {
	m, r := newRegistryMock(t)
	m.rtd["/rtd/en/2.0.0/"] = true
	ctx := context.Background()

	src, err := r.Resolve(ctx, PyPI, "requests", "2.0.0")
	if err != nil || len(src.Roots) != 1 || src.Roots[0] != "https://requests.readthedocs.io/en/2.0.0/" {
		t.Errorf("RTD version slug: %+v, %v", src, err)
	}
	src, err = r.Resolve(ctx, Crate, "my-crate", "0.4.1")
	if err != nil || len(src.Include) != 1 || src.Include[0] != `^/my-crate/0\.4\.1/` || !slices.Contains(src.Exclude, `/src/`) {
		t.Errorf("docs.rs scoping: %+v, %v", src, err)
	}
	src, err = r.Resolve(ctx, Go, "github.com/BigCorp/lib", "v1.9.0")
	if err != nil || len(src.Include) != 1 {
		t.Fatalf("go: %+v, %v", src, err)
	}
	if _, err := r.Resolve(ctx, "ruby", "rails", "7"); err == nil {
		t.Error("unsupported ecosystem must fail")
	}
	if _, err := r.Resolve(ctx, PyPI, "python", ""); err == nil {
		t.Error("registry-less override needs an explicit version")
	}
	// Override with a pinned version still resolves when the registry is down.
	src, err = r.Resolve(ctx, NPM, "react", "19.0.0")
	if err != nil || src.Kind != "override" || src.Roots[0] != "https://react.dev/reference/react" {
		t.Errorf("react override: %+v, %v", src, err)
	}
}

func TestResolveCachesRegistryLookups(t *testing.T) {
	m, r := newRegistryMock(t)
	for range 3 {
		if _, err := r.Resolve(context.Background(), NPM, "demo", "1.2.3"); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.gets.Load(); got != 1 {
		t.Errorf("registry GETs = %d, want 1 (cached)", got)
	}
	if entries, _ := filepath.Glob(filepath.Join(r.Cache.Dir, "*.json")); len(entries) != 1 {
		t.Errorf("cache files = %v", entries)
	}
}

func TestParseSpecAndComplete(t *testing.T) {
	for in, want := range map[string]Spec{
		"react":                       {Lib: "react"},
		"react@19":                    {Lib: "react", Version: "19"},
		"npm:@types/node@20.1.0":      {Ecosystem: NPM, Lib: "@types/node", Version: "20.1.0"},
		"@scope/pkg":                  {Ecosystem: NPM, Lib: "@scope/pkg"},
		"github.com/spf13/cobra@v1.8": {Ecosystem: Go, Lib: "github.com/spf13/cobra", Version: "v1.8"},
		"pypi:fastapi":                {Ecosystem: PyPI, Lib: "fastapi"},
	} {
		got, err := ParseSpec(in)
		if err != nil || got != want {
			t.Errorf("ParseSpec(%q) = %+v, %v want %+v", in, got, err, want)
		}
	}
	deps := []Dep{{Name: "react", Version: "18.3.1", Ecosystem: NPM}, {Name: "requests", Version: "2.32.3", Ecosystem: PyPI}}
	if s, err := (Spec{Lib: "react"}).Complete(deps); err != nil || s.Ecosystem != NPM || s.Version != "18.3.1" {
		t.Errorf("project completion: %+v %v", s, err)
	}
	if s, err := (Spec{Lib: "fastapi"}).Complete(nil); err != nil || s.Ecosystem != PyPI {
		t.Errorf("override completion: %+v %v", s, err)
	}
	if _, err := (Spec{Lib: "mystery"}).Complete(nil); err == nil {
		t.Error("ambiguous lib must be an error")
	}
}
