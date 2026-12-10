package fetch

import (
	"context"
	"encoding/json"
	"github.com/kasyap1234/webx/internal/testconf"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

const hlDoc = "# Acme API\n\n" +
	"Acme is a payments platform. It ships SDKs for Go and Python. Everything is versioned.\n\n" +
	"## Rate limits\n\n" +
	"The rate limit is 100 requests per minute per key. Exceeding it returns HTTP 429. Retry after the delay in the Retry-After header.\n\n" +
	"## Pricing\n\n" +
	"| Plan | Price | Seats |\n|------|-------|-------|\n| Free | $0 | 1 |\n| Team | $49 | 10 |\n\n" +
	"## Install\n\n" +
	"- Install the CLI with brew\n- Run acme login\n- Verify with acme whoami\n\n" +
	"```bash\n# not a heading\nbrew install acme\nacme login --token $TOKEN\n```\n\n" +
	"## Changelog\n\nVersion 2.1 added webhooks. Version 2.0 dropped Python 2 support. We thank our contributors.\n"

// top is the highest-scoring highlight; results themselves are in document order.
func top(hs []Highlight) Highlight {
	var best Highlight
	for _, h := range hs {
		if h.Score > best.Score {
			best = h
		}
	}
	return best
}

func TestSegmentKeepsStructuresWhole(t *testing.T) {
	ps := segmentPassages(hlDoc)
	var code, row, item, prose *passage
	for i := range ps {
		p := &ps[i]
		switch {
		case strings.HasPrefix(p.text, "```bash"):
			code = p
		case strings.Contains(p.text, "| Team | $49"):
			row = p
		case strings.HasPrefix(p.text, "- Run acme login"):
			item = p
		case strings.Contains(p.text, "rate limit is 100"):
			prose = p
		}
	}
	if code == nil || !strings.Contains(code.text, "acme login --token") || !strings.HasSuffix(code.text, "```") {
		t.Fatalf("code block split or lost: %+v", code)
	}
	if strings.Contains(code.path, "not a heading") {
		t.Fatal("fenced '# comment' leaked into the heading path")
	}
	if row == nil || !strings.HasPrefix(row.text, "| Plan | Price | Seats |") || strings.Contains(row.text, "| Free |") {
		t.Fatalf("table row must carry its header and only its own row: %+v", row)
	}
	if item == nil || strings.Contains(item.text, "brew") {
		t.Fatalf("list item must stand alone: %+v", item)
	}
	if prose == nil || prose.path != "Acme API > Rate limits" || strings.Count(prose.text, ". ") > 2 {
		t.Fatalf("prose passage / heading path wrong: %+v", prose)
	}
}

func TestSentenceSplittingEdgeCases(t *testing.T) {
	cases := map[string]int{
		"Use e.g. foo or bar. Then stop.":                  2,
		"Version 3.5 shipped. See `a. b` for more.":        2,
		"Dr. Smith wrote it. It works!":                    2,
		"日本語の文です。二つ目の文です。":                                 2,
		"No terminator at the end":                         1,
		"Is it? Yes. Really? lowercase continues? fine. X": 6,
	}
	for in, want := range cases {
		if got := len(sentenceSpans(in)); got != want {
			t.Errorf("%q: %d sentences, want %d", in, got, want)
		}
	}
}

func TestHighlightsRankingAndOrder(t *testing.T) {
	doc := &Document{Markdown: hlDoc}
	hs := Highlights(doc, "what is the rate limit per minute", 200)
	if len(hs) == 0 || !strings.Contains(top(hs).Text, "100 requests per minute") {
		t.Fatalf("rate-limit passage must lead: %+v", hs)
	}
	if b := top(hs); b.HeadingPath != "Acme API > Rate limits" || b.Score <= 0 {
		t.Fatalf("path/score missing: %+v", b)
	}
	hs = Highlights(doc, "team plan price", 200)
	if len(hs) == 0 || !strings.Contains(top(hs).Text, "| Team | $49") {
		t.Fatalf("table row must win for pricing: %+v", hs)
	}
	hs = Highlights(doc, "brew install acme", 500)
	if len(hs) == 0 || !strings.Contains(top(hs).Text, "```bash") {
		t.Fatalf("code block must win for install command: %+v", hs)
	}
	if got := Highlights(doc, "quantum entanglement", 500); got == nil || len(got) != 0 {
		t.Fatalf("no match must be empty, got %v", got)
	}
}

func TestHighlightsDocumentOrderAndVerbatim(t *testing.T) {
	set := ExtractHighlights(context.Background(), hlDoc, "acme login version webhooks rate limit", HighlightOptions{Budget: 1000})
	last := -1
	for _, h := range set.Highlights {
		if strings.HasPrefix(h.Text, "| ") {
			continue // table passages are header+row, not contiguous
		}
		i := strings.Index(hlDoc, h.Text)
		if i < 0 {
			t.Fatalf("highlight is not verbatim: %q", h.Text)
		}
		if i < last {
			t.Fatalf("highlights not in document order at %q", h.Text)
		}
		last = i
	}
}

func TestHighlightsBudgetAndAccounting(t *testing.T) {
	big := strings.Repeat("The rate limit applies to every key and every endpoint. ", 400)
	for _, budget := range []int{10, 40, 100} {
		set := ExtractHighlights(context.Background(), big, "rate limit", HighlightOptions{Budget: budget})
		if set.TokensReturned > budget || len(set.Highlights) == 0 {
			t.Fatalf("budget %d: returned %d tokens in %d highlights", budget, set.TokensReturned, len(set.Highlights))
		}
		if set.TokensFull != estTokens(big) || set.TokensSaved != set.TokensFull-set.TokensReturned {
			t.Fatalf("accounting off: %+v", set.TokenStats)
		}
	}
	// A single passage above the whole budget is cut, not dropped.
	huge := "```\n" + strings.Repeat("rate limit line\n", 100) + "```"
	set := ExtractHighlights(context.Background(), huge, "rate limit", HighlightOptions{Budget: 20})
	if len(set.Highlights) == 0 || set.TokensReturned > 20 {
		t.Fatalf("oversized top passage: %+v", set.TokenStats)
	}
}

func TestHighlightsUTF8Safe(t *testing.T) {
	md := "## 設定\n\n" + strings.Repeat("レート制限は毎分百回です。", 200) + "\n\n" + strings.Repeat("émoji 😀 rate limit ", 300)
	for _, budget := range []int{3, 17, 101} {
		set := ExtractHighlights(context.Background(), md, "rate limit レート制限", HighlightOptions{Budget: budget})
		for _, h := range set.Highlights {
			if !utf8.ValidString(h.Text) || !utf8.ValidString(h.HeadingPath) {
				t.Fatalf("budget %d produced invalid UTF-8: %q", budget, h.Text)
			}
		}
	}
}

func TestHighlightsEmbedRerankAndFailureFallback(t *testing.T) {
	md := "Alpha covers pricing tiers in detail for teams.\n\nBeta covers pricing tiers for enterprise customers only.\n"
	pick := func(want string) EmbedFunc {
		return func(_ context.Context, texts []string) ([][]float32, error) {
			out := make([][]float32, len(texts))
			for i, s := range texts {
				out[i] = []float32{0, 1}
				if strings.Contains(s, want) {
					out[i] = []float32{1, 0}
				}
			}
			out[0] = []float32{1, 0}
			return out, nil
		}
	}
	set := ExtractHighlights(context.Background(), md, "pricing tiers", HighlightOptions{Budget: 15, Embed: pick("Beta")})
	if len(set.Highlights) != 1 || !strings.HasPrefix(set.Highlights[0].Text, "Beta") {
		t.Fatalf("embedding should promote Beta under a one-passage budget: %+v", set.Highlights)
	}
	failing := func(context.Context, []string) ([][]float32, error) { return nil, context.DeadlineExceeded }
	if set := ExtractHighlights(context.Background(), md, "pricing tiers", HighlightOptions{Embed: failing}); len(set.Highlights) != 2 {
		t.Fatalf("embedder failure must fall back to BM25: %+v", set.Highlights)
	}
}

func TestProximityAndPhraseBeatScatter(t *testing.T) {
	md := "Limit the number of requests. The default rate is documented elsewhere.\n\n" +
		"The rate limit is enforced per key.\n"
	hs := Highlights(&Document{Markdown: md}, "rate limit", 500)
	if len(hs) == 0 || !strings.Contains(top(hs).Text, "rate limit is enforced") {
		t.Fatalf("adjacent phrase must outrank scattered terms: %+v", hs)
	}
}

func TestQuestionWithoutLLMReturnsNullAnswer(t *testing.T) {
	res := AnswerQuestion(context.Background(), hlDoc, "what is the rate limit?", QuestionOptions{})
	if res.Answer != nil || len(res.Highlights) == 0 {
		t.Fatalf("want null answer + highlights, got %+v", res)
	}
	b, _ := json.Marshal(res)
	if !strings.Contains(string(b), `"answer":null`) || !strings.Contains(string(b), `"tokens_saved"`) {
		t.Fatalf("answer must serialize as explicit null with accounting: %s", b)
	}
}

func TestQuestionWithLLMCitesHighlights(t *testing.T) {
	var prompt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		prompt = body.Messages[1].Content
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"100 requests per minute [1]."}}]}`))
	}))
	defer srv.Close()
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.Base, s.LLM.Model = srv.URL, "stub" })
	verify := func(answer string, ev map[int]string) ([]int, []int) {
		if strings.Contains(ev[1], "100 requests") {
			return []int{1}, nil
		}
		return nil, []int{1}
	}
	res := AnswerQuestion(context.Background(), hlDoc, "what is the rate limit?", QuestionOptions{Verify: verify})
	if res.Answer == nil || !strings.Contains(*res.Answer, "[1]") || res.Model != "stub" {
		t.Fatalf("answer = %+v", res)
	}
	if !strings.Contains(prompt, "[1] (Acme API > Rate limits)") || len(res.Citations) != 1 || len(res.Unverified) != 0 {
		t.Fatalf("prompt/citations wrong: %q %+v", prompt, res)
	}
}

func TestQuestionLLMErrorKeepsHighlights(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"nope"}}`, http.StatusUnauthorized)
	}))
	defer srv.Close()
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.Base = srv.URL })
	res := AnswerQuestion(context.Background(), hlDoc, "rate limit", QuestionOptions{})
	if res.Answer != nil || res.AnswerError == "" || len(res.Highlights) == 0 {
		t.Fatalf("got %+v", res)
	}
}

func BenchmarkHighlights(b *testing.B) {
	md := strings.Repeat(hlDoc, 200)
	b.ReportAllocs()
	for b.Loop() {
		ExtractHighlights(context.Background(), md, "rate limit per minute", HighlightOptions{})
	}
}
