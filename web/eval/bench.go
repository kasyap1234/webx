package eval

// bench.go: harness for public QA benchmarks of the SimpleQA-Verified /
// FreshQA shape: a question, a gold answer string and optionally gold source
// URLs. A question counts as answered when the gold answer appears in the
// text of the top-k retrieved passages (snippets, highlights or fetched page
// content). It is a retrieval-grounding metric, not an LLM-graded one, so it
// is cheap, deterministic and comparable across engines. The loader and
// scorer do no network I/O themselves; the Retriever supplies the evidence.

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	"github.com/kasyap1234/webx/web/search"
)

// BenchItem is one benchmark question.
type BenchItem struct {
	Question string   `json:"question"`
	Answers  []string `json:"answers"`             // any one appearing counts
	GoldURLs []string `json:"gold_urls,omitempty"` // optional supporting pages
}

// Passage is one retrieved piece of evidence.
type Passage struct {
	URL  string
	Text string
}

// Retriever returns the ranked evidence for a question.
type Retriever func(ctx context.Context, question string) ([]Passage, error)

// LoadBenchmark reads a .jsonl, .json (array) or .csv benchmark file.
// Column / key aliases cover SimpleQA-Verified (problem, answer, urls),
// FreshQA (question, answer_0..answer_9) and plain (question, answer).
func LoadBenchmark(path string) ([]BenchItem, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	switch strings.ToLower(filepath.Ext(path)) {
	case ".csv":
		return ParseBenchCSV(f)
	case ".json":
		return parseBenchJSONArray(f)
	default: // .jsonl and anything else
		return ParseBenchJSONL(f)
	}
}

var (
	questionKeys = []string{"question", "problem", "query", "prompt"}
	urlKeys      = []string{"gold_urls", "urls", "url", "sources", "source_urls", "metadata_urls"}
)

// ParseBenchCSV parses CSV with a header row; see LoadBenchmark.
func ParseBenchCSV(r io.Reader) ([]BenchItem, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	header, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("benchmark csv: header: %w", err)
	}
	cols := make([]string, len(header))
	for i, h := range header {
		cols[i] = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, bom)))
	}
	var items []BenchItem
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("benchmark csv: %w", err)
		}
		fields := make(map[string]any, len(cols))
		for i, c := range cols {
			if i < len(rec) {
				fields[c] = rec[i]
			}
		}
		if it, ok := itemFromFields(fields); ok {
			items = append(items, it)
		}
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("benchmark csv: no rows with a question and an answer (need columns like question/problem + answer)")
	}
	return items, nil
}

// ParseBenchJSONL parses one JSON object per line.
func ParseBenchJSONL(r io.Reader) ([]BenchItem, error) {
	var items []BenchItem
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			return nil, fmt.Errorf("benchmark jsonl line %d: %w", line, err)
		}
		if it, ok := itemFromFields(lowerKeys(m)); ok {
			items = append(items, it)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("benchmark jsonl: no usable rows")
	}
	return items, nil
}

func parseBenchJSONArray(r io.Reader) ([]BenchItem, error) {
	var rows []map[string]any
	if err := json.NewDecoder(r).Decode(&rows); err != nil {
		return nil, fmt.Errorf("benchmark json: %w", err)
	}
	var items []BenchItem
	for _, m := range rows {
		if it, ok := itemFromFields(lowerKeys(m)); ok {
			items = append(items, it)
		}
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("benchmark json: no usable rows")
	}
	return items, nil
}

func lowerKeys(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[strings.ToLower(k)] = v
	}
	return out
}

// itemFromFields maps loosely-named fields onto a BenchItem. Values may be
// strings or (JSON) arrays of strings.
func itemFromFields(f map[string]any) (BenchItem, bool) {
	var it BenchItem
	for _, k := range questionKeys {
		if s := stringsOf(f[k]); len(s) > 0 {
			it.Question = s[0]
			break
		}
	}
	// "answer", "gold_answer", "target", FreshQA's answer_0..answer_9, and any
	// "answers" array all contribute alternative gold strings.
	for k, v := range f {
		if k == "answer" || k == "answers" || k == "gold_answer" || k == "target" ||
			strings.HasPrefix(k, "answer_") {
			it.Answers = append(it.Answers, stringsOf(v)...)
		}
	}
	for _, k := range urlKeys {
		for _, s := range stringsOf(f[k]) {
			it.GoldURLs = append(it.GoldURLs, splitURLs(s)...)
		}
	}
	it.Answers = dedupNonEmpty(it.Answers)
	return it, it.Question != "" && len(it.Answers) > 0
}

func stringsOf(v any) []string {
	switch x := v.(type) {
	case string:
		if s := strings.TrimSpace(x); s != "" {
			return []string{s}
		}
	case []any:
		var out []string
		for _, e := range x {
			out = append(out, stringsOf(e)...)
		}
		return out
	case float64:
		return []string{fmt.Sprint(x)}
	}
	return nil
}

// splitURLs splits a cell holding several URLs on commas, pipes, semicolons
// or whitespace, keeping only http(s) tokens.
func splitURLs(s string) []string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == '|' || r == ';' || unicode.IsSpace(r)
	})
	out := parts[:0]
	for _, p := range parts {
		if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
			out = append(out, p)
		}
	}
	return out
}

func dedupNonEmpty(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// normalizeText lowercases and reduces s to space-separated letter/digit
// runs, so punctuation, casing and whitespace never decide a match.
func normalizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := true
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(unicode.ToLower(r))
			space = false
		} else if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// ContainsAnswer reports whether answer appears in text on word boundaries
// (so the answer "7" does not match "1970").
func ContainsAnswer(text, answer string) bool {
	a := normalizeText(answer)
	if a == "" {
		return false
	}
	return strings.Contains(" "+normalizeText(text)+" ", " "+a+" ")
}

// BenchResult is one question's outcome.
type BenchResult struct {
	Question   string `json:"question"`
	Answered   bool   `json:"answered"`              // gold answer within top-k passages
	AnswerRank int    `json:"answer_rank,omitempty"` // 1-based rank of the first passage containing it
	GoldURLHit bool   `json:"gold_url_hit,omitempty"`
	Err        string `json:"err,omitempty"`
}

// BenchReport aggregates a benchmark run.
type BenchReport struct {
	K            int           `json:"k"`
	Questions    int           `json:"questions"`
	Answered     int           `json:"answered"`
	Accuracy     float64       `json:"accuracy"` // answered / questions
	MRR          float64       `json:"mrr"`      // over answer_rank
	WithGoldURLs int           `json:"with_gold_urls"`
	GoldURLHits  int           `json:"gold_url_hits"`
	Errors       int           `json:"errors"`
	Results      []BenchResult `json:"results"`
}

// Text renders the report.
func (r *BenchReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "benchmark: %d questions, top-%d\n", r.Questions, r.K)
	fmt.Fprintf(&b, "answer-in-top-k: %.1f%% (%d/%d)   MRR: %.3f\n", r.Accuracy*100, r.Answered, r.Questions, r.MRR)
	if r.WithGoldURLs > 0 {
		fmt.Fprintf(&b, "gold-url-in-top-k: %.1f%% (%d/%d)\n", float64(r.GoldURLHits)/float64(r.WithGoldURLs)*100, r.GoldURLHits, r.WithGoldURLs)
	}
	if r.Errors > 0 {
		fmt.Fprintf(&b, "retrieval errors: %d\n", r.Errors)
	}
	return b.String()
}

// ScoreItem grades one question against its retrieved passages (top k).
func ScoreItem(it BenchItem, passages []Passage, k int) BenchResult {
	res := BenchResult{Question: it.Question}
	if k > 0 && len(passages) > k {
		passages = passages[:k]
	}
	for i, p := range passages {
		if !res.Answered {
			for _, a := range it.Answers {
				if ContainsAnswer(p.Text, a) {
					res.Answered, res.AnswerRank = true, i+1
					break
				}
			}
		}
		if !res.GoldURLHit && matchesGoldURL(p.URL, it.GoldURLs) {
			res.GoldURLHit = true
		}
	}
	return res
}

func matchesGoldURL(u string, gold []string) bool {
	nu := normalizeURLForMatch(u)
	for _, g := range gold {
		if nu != "" && nu == normalizeURLForMatch(g) {
			return true
		}
	}
	return false
}

func normalizeURLForMatch(u string) string {
	u = strings.ToLower(strings.TrimSpace(u))
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	u = strings.TrimPrefix(u, "www.")
	if i := strings.IndexByte(u, '#'); i >= 0 {
		u = u[:i]
	}
	return strings.TrimSuffix(u, "/")
}

// RunBenchmark retrieves evidence for every item (workers in parallel) and
// scores answer-in-top-k. Results land by index so the report is deterministic.
func RunBenchmark(ctx context.Context, items []BenchItem, k, workers int, ret Retriever, logf func(string, ...any)) *BenchReport {
	if k <= 0 {
		k = 10
	}
	workers = max(workers, 1)
	rep := &BenchReport{K: k, Questions: len(items), Results: make([]BenchResult, len(items))}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			passages, err := ret(ctx, it.Question)
			if err != nil {
				rep.Results[i] = BenchResult{Question: it.Question, Err: err.Error()}
				return
			}
			rep.Results[i] = ScoreItem(it, passages, k)
		}()
	}
	wg.Wait()
	for i, r := range rep.Results {
		if r.Err != "" {
			rep.Errors++
		}
		if r.Answered {
			rep.Answered++
			rep.MRR += 1 / float64(r.AnswerRank)
		}
		if len(items[i].GoldURLs) > 0 {
			rep.WithGoldURLs++
			if r.GoldURLHit {
				rep.GoldURLHits++
			}
		}
	}
	if n := float64(len(items)); n > 0 {
		rep.Accuracy = float64(rep.Answered) / n
		rep.MRR /= n
	}
	if logf != nil {
		logf("benchmark done: %d/%d answered", rep.Answered, rep.Questions)
	}
	return rep
}

// SearchRetriever adapts webx search into a Retriever. With scrape, passages
// carry fetched page content (the SimpleQA-style "agent reads the page" mode);
// without it, provider snippets only.
func SearchRetriever(num int, providers []string, scrape bool) Retriever {
	return func(ctx context.Context, q string) ([]Passage, error) {
		resp := search.Search(ctx, search.Request{
			Query: q, Num: num, Providers: providers, Scrape: scrape,
		})
		if len(resp.Results) == 0 && len(resp.Errors) > 0 {
			return nil, fmt.Errorf("search failed: %v", resp.Errors)
		}
		out := make([]Passage, 0, len(resp.Results))
		for _, r := range resp.Results {
			text := r.Title + "\n" + r.Snippet + "\n" + r.Content + "\n" + strings.Join(r.Highlights, "\n")
			out = append(out, Passage{URL: r.URL, Text: text})
		}
		return out, nil
	}
}

// bom is the UTF-8 byte order mark some CSV exporters prepend to the header.
const bom = "\xef\xbb\xbf"
