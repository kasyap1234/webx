package serve

import (
	"context"
	"github.com/kasyap1234/webx/internal/testconf"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kasyap1234/webx/web/fetch"
)

const readPage = "# Acme\n\n## Rate limits\n\nThe rate limit is 100 requests per minute per key. Exceeding it returns HTTP 429.\n\n" +
	"## Pricing\n\n| Plan | Price |\n|---|---|\n| Free | $0 |\n| Team | $49 |\n\n## About\n\nAcme was founded in 2019 by two engineers.\n"

func stubReadPage(t *testing.T) {
	t.Helper()
	stubFetch(t, func(_ context.Context, req fetch.FetchRequest) (*fetch.Document, error) {
		return &fetch.Document{URL: req.URL, FinalURL: req.URL, Title: "Acme", Markdown: readPage, TextLength: len(readPage)}, nil
	})
}

func noLLM(t *testing.T) {
	t.Helper()
	testconf.Set(t, fetch.Configure, fetch.Settings{})
}

func dataOf(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	d, _ := out["data"].(map[string]any)
	if d == nil {
		t.Fatalf("no data in %v", out)
	}
	return d
}

func TestScrapeHighlightsFormat(t *testing.T) {
	stubReadPage(t)
	srv, _ := testServer(t)
	for _, body := range []string{
		`{"url":"https://x.example","formats":["highlights"],"highlights_query":"rate limit per minute"}`,
		`{"url":"https://x.example","formats":["highlights"],"query":"rate limit per minute"}`,
	} {
		code, out := post(t, srv.URL+"/scrape", body)
		if code != 200 {
			t.Fatalf("%s -> %d %v", body, code, out)
		}
		d := dataOf(t, out)
		hs, _ := d["highlights"].([]any)
		if len(hs) == 0 || !strings.Contains(hs[0].(map[string]any)["text"].(string), "100 requests per minute") {
			t.Fatalf("highlights = %v", d["highlights"])
		}
		if _, has := d["markdown"]; has {
			t.Fatal("full markdown must be dropped when only highlights were asked for")
		}
		if d["tokens_full"].(float64) <= d["tokens_returned"].(float64) || d["tokens_saved"].(float64) <= 0 {
			t.Fatalf("token accounting missing: %v", d)
		}
	}
}

func TestScrapeHighlightsKeepsMarkdownWhenAsked(t *testing.T) {
	stubReadPage(t)
	srv, _ := testServer(t)
	_, out := post(t, srv.URL+"/scrape", `{"url":"https://x.example","formats":["markdown","highlights"],"query":"pricing team"}`)
	d := dataOf(t, out)
	if d["markdown"] == nil || d["highlights"] == nil {
		t.Fatalf("want both markdown and highlights: %v", d)
	}
}

func TestScrapeQuestionWithoutLLMIsHonest(t *testing.T) {
	noLLM(t)
	stubReadPage(t)
	srv, _ := testServer(t)
	code, out := post(t, srv.URL+"/scrape", `{"url":"https://x.example","formats":["question"],"question":"what is the rate limit?"}`)
	d := dataOf(t, out)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if v, has := d["answer"]; !has || v != nil {
		t.Fatalf("answer must be an explicit null, got %v (present=%v)", v, has)
	}
	if hs, _ := d["highlights"].([]any); len(hs) == 0 {
		t.Fatalf("top highlights must still be returned: %v", d)
	}
}

func TestScrapeQuestionWithLLMVerifiesCitations(t *testing.T) {
	stubReadPage(t)
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"The rate limit is 100 requests per minute per key [1]."}}]}`))
	}))
	defer llm.Close()
	testconf.Update(t, fetch.Configure, func(s *fetch.Settings) { s.LLM.Base, s.LLM.Model = llm.URL, "stub" })
	srv, _ := testServer(t)
	_, out := post(t, srv.URL+"/scrape", `{"url":"https://x.example","formats":["question"],"question":"what is the rate limit?"}`)
	d := dataOf(t, out)
	if !strings.Contains(d["answer"].(string), "[1]") {
		t.Fatalf("answer = %v", d["answer"])
	}
	if c, _ := d["citations"].([]any); len(c) != 1 {
		t.Fatalf("citation check = %v / %v", d["citations"], d["unverified_citations"])
	}
}

func TestScrapeReadFormatsValidateParameters(t *testing.T) {
	stubReadPage(t)
	srv, _ := testServer(t)
	for _, body := range []string{
		`{"url":"https://x.example","formats":["highlights"]}`,
		`{"url":"https://x.example","formats":["question"]}`,
		`{"url":"https://x.example","formats":["highlights"],"query":"` + strings.Repeat("a", 10_001) + `"}`,
	} {
		if code, _ := post(t, srv.URL+"/scrape", body); code != http.StatusBadRequest {
			t.Errorf("%.80s -> %d, want 400", body, code)
		}
	}
}

func TestV2ScrapeFirecrawlShapes(t *testing.T) {
	noLLM(t)
	stubReadPage(t)
	srv, _ := testServer(t)
	code, out := post(t, srv.URL+"/v2/scrape", `{"url":"https://x.example","formats":[{"type":"highlights","query":"team plan price"}]}`)
	d := dataOf(t, out)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	hs, ok := d["highlights"].([]any)
	if !ok || len(hs) == 0 {
		t.Fatalf("highlights = %v", d["highlights"])
	}
	if s, isStr := hs[0].(string); !isStr || !strings.Contains(strings.Join(anyStrings(hs), "\n"), "| Team | $49 |") {
		t.Fatalf("v2 highlights must be verbatim strings, got %T %v", hs[0], s)
	}
	if _, has := d["markdown"]; has {
		t.Fatal("v2 highlights-only must not carry markdown")
	}

	_, out = post(t, srv.URL+"/v2/scrape", `{"url":"https://x.example","formats":[{"type":"question","question":"who founded acme?"}]}`)
	d = dataOf(t, out)
	if v, has := d["answer"]; !has || v != nil {
		t.Fatalf("v2 question without LLM must carry answer:null, got %v", d)
	}
	if _, has := d["highlights"]; has {
		t.Fatal("bare v2 question returns the answer, not highlights")
	}

	if code, _ := post(t, srv.URL+"/v2/scrape", `{"url":"https://x.example","formats":[{"type":"highlights"}]}`); code != http.StatusBadRequest {
		t.Fatalf("highlights without query -> %d, want 400", code)
	}
}

func anyStrings(in []any) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i], _ = v.(string)
	}
	return out
}
