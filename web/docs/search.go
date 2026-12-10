package docs

import (
	"context"
	"html"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"golang.org/x/sync/errgroup"
)

// SearchOptions selects packs and bounds the answer.
type SearchOptions struct {
	Query     string
	Lib       string // restrict to one library ("" = all installed)
	Version   string // version or prefix; default: newest installed per library
	Ecosystem string
	K         int // max results (default 8)
	MaxTokens int // token budget for all returned text (default 2000)
}

// Result is one passage from one pack, with its provenance.
type Result struct {
	Lib         string  `json:"lib"`
	Version     string  `json:"version"`
	Ecosystem   string  `json:"ecosystem"`
	URL         string  `json:"url"`
	Title       string  `json:"title,omitempty"`
	HeadingPath string  `json:"heading_path,omitempty"`
	Text        string  `json:"text"`
	EstTokens   int     `json:"est_tokens"`
	Score       float64 `json:"score"`
}

const (
	defaultK         = 8
	defaultMaxTokens = 2000
	rrfK             = 60.0 // reciprocal-rank-fusion constant
	minSliceTokens   = 40   // below this a budget remainder isn't worth a passage
)

// Search queries installed packs (bm25, fused with embedding cosine when the
// pack carries vectors and an embed model is configured) and returns the best
// matching passages across them within the token budget. Packs are queried
// concurrently; per-pack scores are normalized to the pack's best hit before
// merging, since raw bm25 does not compare across corpora.
func (s Store) Search(ctx context.Context, opt SearchOptions) ([]Result, error) {
	if opt.K <= 0 {
		opt.K = defaultK
	}
	if opt.MaxTokens <= 0 {
		opt.MaxTokens = defaultMaxTokens
	}
	packs, err := s.selectPacks(opt)
	if err != nil || len(packs) == 0 {
		return nil, err
	}
	per := make([][]Result, len(packs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for i, m := range packs {
		g.Go(func() error {
			// A broken pack must not sink the whole search.
			if rs, err := s.searchPack(gctx, m, opt); err == nil {
				per[i] = rs
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	var all []Result
	for _, rs := range per {
		normalizeScores(rs)
		all = append(all, rs...)
	}
	sort.SliceStable(all, func(a, b int) bool {
		x, y := all[a], all[b]
		switch {
		case x.Score != y.Score:
			return x.Score > y.Score
		case x.Lib != y.Lib:
			return x.Lib < y.Lib
		case x.Version != y.Version:
			return x.Version < y.Version
		case x.Ecosystem != y.Ecosystem:
			return x.Ecosystem < y.Ecosystem
		}
		return x.URL < y.URL
	})
	return withinBudget(all, opt.K, opt.MaxTokens), nil
}

// normalizeScores rescales one pack's engine scores (best-first) so its top
// hit is 1.0 and the rest keep their relative strength, which makes packs
// comparable: a pack whose runner-up is nearly as good as its best is not
// ranked behind another pack's weak first hit. Without usable scores it falls
// back to a reciprocal-rank decay.
func normalizeScores(rs []Result) {
	top := 0.0
	for _, r := range rs {
		top = max(top, r.Score)
	}
	for n := range rs {
		if top > 0 {
			rs[n].Score = max(rs[n].Score, 0) / top
		} else {
			rs[n].Score = 1 / (rrfK + float64(n) + 1)
		}
	}
}

// selectPacks filters installed packs; without an explicit version only the
// newest pack of each library participates.
func (s Store) selectPacks(opt SearchOptions) ([]Manifest, error) {
	all, err := s.List() // newest version first within a library
	if err != nil {
		return nil, err
	}
	spec := Spec{Ecosystem: opt.Ecosystem, Lib: opt.Lib, Version: opt.Version}
	seen := map[string]bool{}
	var out []Manifest
	for _, m := range all {
		key := m.Ecosystem + ":" + m.Lib
		if opt.Lib != "" && !spec.matches(m) && !libAlias(m.Lib, opt.Lib) {
			continue
		}
		if opt.Lib == "" && opt.Ecosystem != "" && m.Ecosystem != opt.Ecosystem {
			continue
		}
		if opt.Version != "" && !hasVersionPrefix(m.Version, opt.Version) {
			continue
		}
		if opt.Version == "" && seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, m)
	}
	return out, nil
}

// libAlias lets `--lib gin` find github.com/gin-gonic/gin: the final path
// element of a module/scoped name is accepted as a short name.
func libAlias(full, short string) bool {
	return strings.HasSuffix(full, "/"+short)
}

func (s Store) searchPack(ctx context.Context, m Manifest, opt SearchOptions) ([]Result, error) {
	idx, err := index.OpenWith(s.DBPath(m.Ecosystem, m.Lib, m.Version), index.OpenOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer idx.Close()

	want := opt.K * 2
	var hits []index.Hit
	semantic := m.Embedded && index.SemanticEnabled()
	if semantic {
		hits, err = idx.QuerySemantic(ctx, opt.Query, want)
	}
	if !semantic || err != nil { // no vectors, or model mismatch: lexical still answers
		if hits, err = idx.Query(ctx, opt.Query, want); err != nil {
			return nil, err
		}
	}
	terms := queryTerms(opt.Query)
	out := make([]Result, 0, len(hits))
	for _, h := range hits {
		page, err := idx.Get(ctx, h.URL)
		if err != nil {
			continue
		}
		c := bestChunk(fetch.ChunkMarkdown(page.Body), terms, h.Snippet)
		if c.Text == "" {
			continue
		}
		c.HeadingPath = cleanBreadcrumb(c.HeadingPath)
		out = append(out, Result{
			Lib: m.Lib, Version: m.Version, Ecosystem: m.Ecosystem, URL: h.URL, Title: page.Title,
			HeadingPath: c.HeadingPath, Text: c.Text, EstTokens: c.EstTokens, Score: h.Score,
		})
	}
	return out, nil
}

var mdLinkRe = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)

// cleanBreadcrumb renders a heading path for humans: markdown links reduce to
// their text, anchor glyphs and HTML entities disappear, empty levels drop.
func cleanBreadcrumb(path string) string {
	var parts []string
	for part := range strings.SplitSeq(path, " > ") {
		part = html.UnescapeString(mdLinkRe.ReplaceAllString(part, "$1"))
		if part = strings.TrimSpace(strings.NewReplacer("§", "", "¶", "").Replace(part)); part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " > ")
}

// queryTerms lowercases and splits a query into content words.
func queryTerms(q string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	}) {
		if !index.IsStopword(w) {
			out = append(out, w)
		}
	}
	return out
}

// bestChunk picks the passage that best answers the query: term hits in the
// text count once per distinct term, hits in the heading path count double,
// and containing the engine's own snippet (the semantic/FTS match) is a bonus.
func bestChunk(chunks []fetch.Chunk, terms []string, snippet string) fetch.Chunk {
	probe := strings.ToLower(strings.TrimSpace(strings.Trim(snippet, "…")))
	if utf8.RuneCountInString(probe) > 30 {
		probe = string([]rune(probe)[:30])
	}
	var (
		best  fetch.Chunk
		bestS = -1.0
	)
	for _, c := range chunks {
		text, head := strings.ToLower(c.Text), strings.ToLower(c.HeadingPath)
		score := 0.0
		for _, t := range terms {
			if strings.Contains(text, t) {
				score++
			}
			if strings.Contains(head, t) {
				score += 2
			}
		}
		if probe != "" && strings.Contains(text, probe) {
			score += 3
		}
		if score > bestS {
			best, bestS = c, score
		}
	}
	return best
}

// withinBudget keeps results in rank order until k or the token budget is
// reached. A passage that doesn't fit is skipped (a smaller one may), except
// that the top result is always returned, truncated if it alone is too big.
func withinBudget(rs []Result, k, budget int) []Result {
	var out []Result
	used := 0
	for _, r := range rs {
		if len(out) >= k || budget-used < minSliceTokens && len(out) > 0 {
			break
		}
		if used+r.EstTokens > budget {
			if len(out) > 0 {
				continue
			}
			r.Text, _ = cutRunes(r.Text, budget*4)
			r.EstTokens = (len(r.Text) + 3) / 4
		}
		used += r.EstTokens
		out = append(out, r)
	}
	return out
}

// cutRunes truncates s to at most n bytes on a rune boundary, adding an ellipsis.
func cutRunes(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…", true
}
