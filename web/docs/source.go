package docs

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Source says where one library@version's documentation lives.
type Source struct {
	Lib       string   `json:"lib"`
	Version   string   `json:"version"`
	Ecosystem string   `json:"ecosystem"`
	Kind      string   `json:"kind"`                // override | registry
	Roots     []string `json:"roots"`               // doc sites, crawled within each root's path
	Pages     []string `json:"pages,omitempty"`     // single documents (READMEs at the version tag)
	Include   []string `json:"include,omitempty"`   // path regexes overriding the default per-root scope
	Exclude   []string `json:"exclude,omitempty"`   // path regexes never crawled
	SkipURLs  []string `json:"skip_urls,omitempty"` // URL substrings: fetched for their links, never indexed
}

// Endpoints are the registry bases; tests point them at httptest servers.
type Endpoints struct {
	NPM, PyPI, Crates, GoProxy, PkgGoDev, DocsRS, RawGitHub string
}

// DefaultEndpoints are the public registries.
func DefaultEndpoints() Endpoints {
	return Endpoints{
		NPM: "https://registry.npmjs.org", PyPI: "https://pypi.org", Crates: "https://crates.io",
		GoProxy: "https://proxy.golang.org", PkgGoDev: "https://pkg.go.dev", DocsRS: "https://docs.rs",
		RawGitHub: "https://raw.githubusercontent.com",
	}
}

// Resolver maps library@version to a Source using registry metadata, a
// curated override table, and an on-disk lookup cache.
type Resolver struct {
	HTTP      *http.Client
	Endpoints Endpoints
	Cache     *Cache // nil disables caching
}

// NewResolver returns a Resolver against the public registries.
func NewResolver(cache *Cache) *Resolver {
	return &Resolver{HTTP: &http.Client{Timeout: 20 * time.Second}, Endpoints: DefaultEndpoints(), Cache: cache}
}

//go:embed overrides.json
var overridesJSON []byte

type override struct {
	Registry *bool    `json:"registry"` // false: no registry entry (e.g. the Python stdlib)
	Roots    []string `json:"roots"`
	Pages    []string `json:"pages"`
	Exclude  []string `json:"exclude"`
}

var overrides = func() map[string]override {
	m := map[string]override{}
	if err := json.Unmarshal(overridesJSON, &m); err != nil {
		panic("docs: bad overrides.json: " + err.Error()) // build-time invariant
	}
	return m
}()

// HasOverride reports whether lib is in the curated table for eco.
func HasOverride(eco, lib string) bool { _, ok := overrides[eco+":"+lib]; return ok }

// repoMeta is what each registry yields before common source assembly.
type repoMeta struct {
	Version string
	Docs    []string // candidate documentation URLs, best first
	Repo    string   // repository URL (any git form)
	Ref     string   // exact commit when the registry knows it
}

// Resolve finds the documentation source for lib at version ("" = latest).
func (r *Resolver) Resolve(ctx context.Context, eco, lib, version string) (*Source, error) {
	version = strings.TrimSpace(version)
	ov, hasOv := overrides[eco+":"+lib]
	var (
		meta repoMeta
		err  error
	)
	if !hasOv || ov.Registry == nil || *ov.Registry {
		meta, err = r.metadata(ctx, eco, lib, version)
		if err != nil && !(hasOv && version != "") {
			return nil, fmt.Errorf("resolve %s %s@%s: %w", eco, lib, version, err)
		}
	}
	if meta.Version != "" {
		version = meta.Version
	}
	if version == "" {
		return nil, fmt.Errorf("resolve %s %s: a version is required", eco, lib)
	}
	src := &Source{Lib: lib, Version: version, Ecosystem: eco, Kind: "registry"}
	if hasOv {
		src.Kind = "override"
		major, minor := majorMinor(version)
		fill := strings.NewReplacer("{version}", version, "{major}", major, "{minor}", minor)
		for _, root := range ov.Roots {
			src.Roots = append(src.Roots, fill.Replace(root))
		}
		for _, p := range ov.Pages {
			src.Pages = append(src.Pages, fill.Replace(p))
		}
		src.Exclude = ov.Exclude
	} else {
		r.registryRoots(ctx, src, meta)
	}
	if page := r.readmePage(ctx, meta, version); page != "" {
		src.Pages = append(src.Pages, page)
	}
	if len(src.Roots)+len(src.Pages) == 0 {
		return nil, fmt.Errorf("no documentation source found for %s %s@%s", eco, lib, version)
	}
	return src, nil
}

func (r *Resolver) metadata(ctx context.Context, eco, lib, version string) (repoMeta, error) {
	switch eco {
	case Go:
		return r.goMeta(ctx, lib, version)
	case NPM:
		return r.npmMeta(ctx, lib, version)
	case PyPI:
		return r.pypiMeta(ctx, lib, version)
	case Crate:
		return r.crateMeta(ctx, lib, version)
	}
	return repoMeta{}, fmt.Errorf("unsupported ecosystem %q", eco)
}

// registryRoots derives crawl roots (and scoping) from registry metadata.
func (r *Resolver) registryRoots(ctx context.Context, src *Source, m repoMeta) {
	ep := r.Endpoints
	switch src.Ecosystem {
	case Go:
		src.Roots = []string{fmt.Sprintf("%s/%s@%s", ep.PkgGoDev, src.Lib, src.Version)}
		// Sub-packages link as /<mod>/<sub>@<ver>.
		src.Include = []string{fmt.Sprintf(`^/%s(/[^@]*)?@%s(/|$)`, regexp.QuoteMeta(src.Lib), regexp.QuoteMeta(src.Version))}
		src.SkipURLs = []string{"?tab="} // pkg.go.dev's imports/versions/licenses tabs are not API docs
	case Crate:
		ident := strings.ReplaceAll(src.Lib, "-", "_")
		src.Roots = []string{fmt.Sprintf("%s/%s/%s/%s/", ep.DocsRS, src.Lib, src.Version, ident)}
		src.Include = []string{fmt.Sprintf(`^/%s/%s/`, regexp.QuoteMeta(src.Lib), regexp.QuoteMeta(src.Version))}
		src.Exclude = []string{`/src/`, `/source/`, `/builds?$`, `/features$`}
	}
	for _, d := range m.Docs {
		if root := r.versionedDocs(ctx, d, src.Version); root != "" && !containsStr(src.Roots, root) {
			src.Roots = append(src.Roots, root)
		}
	}
}

// versionedDocs normalizes a registry-declared docs URL: ReadTheDocs sites
// map to the version's slug (falling back to stable/latest); docs.rs and
// source-host URLs are dropped (handled elsewhere); anything else is kept.
func (r *Resolver) versionedDocs(ctx context.Context, raw, version string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "docs.rs", host == "github.com", host == "gitlab.com", host == "pypi.org", host == "crates.io",
		host == "pkg.go.dev", host == "npmjs.com", host == "www.npmjs.com":
		return ""
	case strings.HasSuffix(host, ".readthedocs.io") || strings.HasSuffix(host, ".readthedocs.org") ||
		strings.HasSuffix(host, ".palletsprojects.com"): // Pallets hosts on RTD with the same /<lang>/<slug>/ layout
		return r.readTheDocsRoot(ctx, u, version)
	}
	u.Fragment, u.RawQuery = "", ""
	return u.String()
}

// readTheDocsRoot maps a RTD project URL to /<lang>/<slug>/ for the version,
// probing slugs: exact version, v-prefixed, "M.m.x" (Pallets style), "M.m",
// stable, latest.
func (r *Resolver) readTheDocsRoot(ctx context.Context, u *url.URL, version string) string {
	lang := "en"
	if parts := strings.Split(strings.Trim(u.Path, "/"), "/"); len(parts) > 0 && len(parts[0]) == 2 {
		lang = parts[0]
	}
	base := "https://" + u.Host
	major, minor := majorMinor(version)
	for _, slug := range []string{version, "v" + version, major + "." + minor + ".x", major + "." + minor, "stable", "latest"} {
		// The probe's final URL is the root: "8.1.x" may redirect to "stable",
		// and the crawl scope must follow where the docs actually live.
		if final, ok := r.probe(ctx, fmt.Sprintf("%s/%s/%s/", base, lang, slug)); ok {
			return final
		}
	}
	return fmt.Sprintf("%s/%s/stable/", base, lang)
}

var githubRepoRe = regexp.MustCompile(`github\.com[/:]([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?(?:[/#?].*)?$`)

// githubRepo extracts owner/repo from any GitHub URL form
// (git+https://, git://, ssh, github:owner/repo shorthand).
func githubRepo(raw string) (owner, repo string, ok bool) {
	raw = strings.TrimSpace(raw)
	if rest, found := strings.CutPrefix(raw, "github:"); found {
		raw = "github.com/" + rest
	}
	m := githubRepoRe.FindStringSubmatch(raw)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// readmePage returns the raw README URL at the version's tag (or exact
// commit), probing common tag spellings; "" when none exists.
func (r *Resolver) readmePage(ctx context.Context, m repoMeta, version string) string {
	owner, repo, ok := githubRepo(m.Repo)
	if !ok {
		return ""
	}
	refs := []string{"v" + strings.TrimPrefix(version, "v"), strings.TrimPrefix(version, "v")}
	if m.Ref != "" {
		refs = append([]string{m.Ref}, refs...)
	}
	for _, ref := range refs {
		page := fmt.Sprintf("%s/%s/%s/%s/README.md", r.Endpoints.RawGitHub, owner, repo, ref)
		if r.exists(ctx, page) {
			return page
		}
	}
	return ""
}

// exists reports whether a URL answers 2xx to HEAD.
func (r *Resolver) exists(ctx context.Context, u string) bool {
	_, ok := r.probe(ctx, u)
	return ok
}

// probe HEADs u (following redirects) and returns the final URL when the
// answer is 2xx.
func (r *Resolver) probe(ctx context.Context, u string) (final string, ok bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return "", false
	}
	resp.Body.Close()
	return resp.Request.URL.String(), resp.StatusCode/100 == 2
}

const userAgent = "webx-docs (+https://github.com/kasyap1234/webx)"

// getJSON fetches and decodes a registry document through the cache.
func (r *Resolver) getJSON(ctx context.Context, u string, dst any) error {
	body, err := r.Cache.GetOrFetch(ctx, u, func() ([]byte, error) { return httpGet(ctx, r.HTTP, u, 8<<20) })
	if err != nil {
		return err
	}
	return json.Unmarshal(body, dst)
}

func (r *Resolver) goMeta(ctx context.Context, mod, version string) (repoMeta, error) {
	if version == "" {
		var latest struct{ Version string }
		if err := r.getJSON(ctx, fmt.Sprintf("%s/%s/@latest", r.Endpoints.GoProxy, goEscape(mod)), &latest); err != nil {
			return repoMeta{}, err
		}
		version = latest.Version
	}
	return repoMeta{Version: version, Repo: "https://" + mod}, nil
}

// goEscape applies the module proxy's case encoding (uppercase -> !lower).
func goEscape(mod string) string {
	var b strings.Builder
	for _, c := range mod {
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			c += 'a' - 'A'
		}
		b.WriteRune(c)
	}
	return b.String()
}

func (r *Resolver) npmMeta(ctx context.Context, name, version string) (repoMeta, error) {
	if version == "" {
		version = "latest"
	}
	var doc struct {
		Version    string          `json:"version"`
		Homepage   string          `json:"homepage"`
		Repository json.RawMessage `json:"repository"`
		GitHead    string          `json:"gitHead"`
	}
	if err := r.getJSON(ctx, fmt.Sprintf("%s/%s/%s", r.Endpoints.NPM, url.PathEscape(name), url.PathEscape(version)), &doc); err != nil {
		return repoMeta{}, err
	}
	m := repoMeta{Version: doc.Version, Repo: repoURL(doc.Repository), Ref: doc.GitHead}
	if doc.Homepage != "" {
		m.Docs = []string{doc.Homepage}
	}
	return m, nil
}

// repoURL reads npm's repository field: a string or {url}.
func repoURL(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct{ URL string }
	_ = json.Unmarshal(raw, &o)
	return o.URL
}

func (r *Resolver) pypiMeta(ctx context.Context, name, version string) (repoMeta, error) {
	path := fmt.Sprintf("%s/pypi/%s/json", r.Endpoints.PyPI, url.PathEscape(name))
	if version != "" {
		path = fmt.Sprintf("%s/pypi/%s/%s/json", r.Endpoints.PyPI, url.PathEscape(name), url.PathEscape(version))
	}
	var doc struct {
		Info struct {
			Version     string            `json:"version"`
			HomePage    string            `json:"home_page"`
			DocsURL     string            `json:"docs_url"`
			ProjectURLs map[string]string `json:"project_urls"`
		} `json:"info"`
	}
	if err := r.getJSON(ctx, path, &doc); err != nil {
		return repoMeta{}, err
	}
	m := repoMeta{Version: doc.Info.Version}
	byKey := map[string]string{}
	for k, v := range doc.Info.ProjectURLs {
		byKey[strings.ToLower(strings.TrimSpace(k))] = v
	}
	for _, k := range []string{"documentation", "docs", "doc", "documentation url", "user guide", "manual", "reference"} {
		if v := byKey[k]; v != "" {
			m.Docs = append(m.Docs, v)
		}
	}
	m.Docs = append(m.Docs, doc.Info.DocsURL)
	if !slices.ContainsFunc(m.Docs, func(d string) bool { return d != "" }) {
		// No declared docs: the project homepage is the best remaining lead.
		for _, k := range []string{"homepage", "home", "home-page", "website"} {
			m.Docs = append(m.Docs, byKey[k])
		}
		m.Docs = append(m.Docs, doc.Info.HomePage)
	}
	for _, k := range []string{"source", "repository", "source code", "code", "github", "homepage"} {
		if _, _, ok := githubRepo(byKey[k]); ok {
			m.Repo = byKey[k]
			break
		}
	}
	if m.Repo == "" {
		if _, _, ok := githubRepo(doc.Info.HomePage); ok {
			m.Repo = doc.Info.HomePage
		}
	}
	return m, nil
}

func (r *Resolver) crateMeta(ctx context.Context, name, version string) (repoMeta, error) {
	var doc struct {
		Crate struct {
			MaxStable     string `json:"max_stable_version"`
			Newest        string `json:"newest_version"`
			Documentation string `json:"documentation"`
			Repository    string `json:"repository"`
		} `json:"crate"`
	}
	if err := r.getJSON(ctx, fmt.Sprintf("%s/api/v1/crates/%s", r.Endpoints.Crates, url.PathEscape(name)), &doc); err != nil {
		return repoMeta{}, err
	}
	if version == "" {
		if version = doc.Crate.MaxStable; version == "" {
			version = doc.Crate.Newest
		}
	}
	return repoMeta{Version: version, Docs: []string{doc.Crate.Documentation}, Repo: doc.Crate.Repository}, nil
}

func containsStr(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
