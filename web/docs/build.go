package docs

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/netguard"
)

// BuildOptions bounds a pack build. Zero values pick polite defaults.
type BuildOptions struct {
	Limit        int           // max pages per pack (default 500)
	Concurrency  int           // parallel fetches (default 4)
	RatePerSec   float64       // per-host request rate (default 3)
	Timeout      time.Duration // per page (default 20s)
	IgnoreRobots bool          // robots.txt is honored unless set
	Policy       *netguard.Policy
	Logf         func(string, ...any)
}

const (
	defaultBuildLimit = 500
	crawlDepth        = 5
	minPageBytes      = 80 // shorter pages are nav stubs, not documentation
)

func (o *BuildOptions) defaults() {
	if o.Limit <= 0 {
		o.Limit = defaultBuildLimit
	}
	if o.Timeout <= 0 {
		o.Timeout = 20 * time.Second
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
}

// Build crawls src's doc roots (scoped to each root's path) and pages into a
// fresh pack and installs it in the store. Chunk vectors are included when an
// embedding model is configured (WEBX_EMBED_MODEL). It fails, installing
// nothing, when no page could be indexed.
func (s Store) Build(ctx context.Context, src *Source, opt BuildOptions) (*Manifest, error) {
	opt.defaults()
	if err := validate(src.Ecosystem, src.Lib, src.Version); err != nil {
		return nil, err
	}
	tmp := s.DBPath(src.Ecosystem, src.Lib, src.Version) + ".building"
	if err := os.MkdirAll(filepath.Dir(tmp), 0o755); err != nil {
		return nil, err
	}
	removePackFiles(tmp)
	defer removePackFiles(tmp)

	idx, err := index.Open(tmp)
	if err != nil {
		return nil, fmt.Errorf("open pack: %w", err)
	}
	pages, err := fill(ctx, idx, src, opt)
	if err == nil && pages == 0 {
		err = fmt.Errorf("no documentation pages could be fetched for %s@%s", src.Lib, src.Version)
	}
	if err == nil && index.SemanticEnabled() {
		opt.Logf("embedding %d pages…", pages)
		if ferr := idx.Flush(ctx); ferr != nil {
			opt.Logf("embeddings: %v (pack stays lexical for the missing pages)", ferr)
		} else if aerr := idx.BuildANN(ctx); aerr != nil {
			opt.Logf("ann: %v", aerr)
		}
	}
	if err == nil {
		_ = idx.Vacuum(ctx)
	}
	if cerr := idx.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}

	sum, size, err := fileSHA256(tmp)
	if err != nil {
		return nil, err
	}
	m := Manifest{
		Lib: src.Lib, Version: src.Version, Ecosystem: src.Ecosystem,
		Sources: append(append([]string{}, src.Roots...), src.Pages...),
		BuiltAt: time.Now().UTC().Truncate(time.Second), Pages: pages,
		Embedded: index.SemanticEnabled(), EmbedModel: os.Getenv("WEBX_EMBED_MODEL"),
		Bytes: size, SHA256: sum,
	}
	if err := s.install(tmp, m); err != nil {
		return nil, err
	}
	return &m, nil
}

// removePackFiles deletes a SQLite file and its WAL/SHM siblings.
func removePackFiles(p string) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(p + suffix)
	}
}

// fill indexes src's pages and crawled roots into idx and returns the page count.
func fill(ctx context.Context, idx *index.Index, src *Source, opt BuildOptions) (int, error) {
	total := 0
	put := func(title, rawURL, md string) {
		if len(strings.TrimSpace(md)) < minPageBytes || slices.ContainsFunc(src.SkipURLs, func(s string) bool { return strings.Contains(rawURL, s) }) {
			return
		}
		if idx.Put(ctx, index.Page{URL: rawURL, Title: title, Body: md}) == nil {
			total++
		}
	}
	for _, p := range src.Pages {
		doc, err := fetch.Fetch(ctx, fetch.FetchRequest{URL: p, Timeout: opt.Timeout, Policy: opt.Policy})
		if err != nil {
			opt.Logf("%s: %v", p, err)
			continue
		}
		put(doc.Title, doc.FinalURL, doc.Markdown)
	}
	for _, root := range src.Roots {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		include, err := scopeFor(root, src.Include)
		if err != nil {
			return total, err
		}
		opt.Logf("crawling %s (≤%d pages)", root, opt.Limit-total)
		res, err := fetch.Crawl(ctx, fetch.CrawlRequest{
			Start: root, Limit: max(opt.Limit-total, 1), Depth: crawlDepth,
			Target:   opt.Limit + 1, // relevance-driven early stop is for goals, not for packs
			SameHost: true, Concurrency: opt.Concurrency, RatePerSec: opt.RatePerSec,
			Timeout: opt.Timeout, RespectRobots: !opt.IgnoreRobots, Policy: opt.Policy,
			IncludePaths: include, ExcludePaths: src.Exclude,
		}, opt.Logf)
		if err != nil {
			return total, err
		}
		for _, p := range res.Pages {
			put(p.Title, p.FinalURL, p.Markdown)
		}
		if total >= opt.Limit {
			break
		}
	}
	return total, ctx.Err()
}

// scopeFor returns the include regexes that keep a crawl inside the docs
// subtree rooted at root (explicit patterns win).
func scopeFor(root string, explicit []string) ([]string, error) {
	if len(explicit) > 0 {
		return explicit, nil
	}
	u, err := url.Parse(root)
	if err != nil {
		return nil, fmt.Errorf("root %q: %w", root, err)
	}
	dir := u.Path
	if !strings.HasSuffix(dir, "/") && strings.Contains(path.Base(dir), ".") { // a file: scope to its directory
		dir = path.Dir(dir)
	}
	dir = strings.TrimRight(dir, "/")
	if dir == "" {
		return nil, nil // whole host
	}
	return []string{`^` + regexp.QuoteMeta(dir) + `(/|$)`}, nil
}
