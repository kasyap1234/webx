package serve

// readformats.go — the query-driven scrape formats shared by the native
// /scrape and Firecrawl /v2/scrape: "highlights" (verbatim relevant
// passages) and "question" (an answer grounded in them). Both replace the
// full markdown in the response unless "markdown" is also requested —
// shrinking the payload is the point.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
)

// maxReadQueryChars matches Firecrawl's documented cap on query/question.
const maxReadQueryChars = 10_000

// readSpec is the query-driven read a request asked for; the zero value
// means "just return the document".
type readSpec struct {
	highlightsQuery string
	question        string
	budget          int  // tokens; 0 -> fetch.DefaultHighlightBudget
	keepMarkdown    bool // "markdown" was requested alongside
	firecrawl       bool // v2 response shapes
}

func (sp readSpec) active() bool { return sp.highlightsQuery != "" || sp.question != "" }

// newReadSpec validates the requested formats against their parameters:
// highlights needs a query, question needs a question.
func newReadSpec(fmts map[string]bool, query, question string, budget int) (readSpec, error) {
	sp := readSpec{budget: budget, keepMarkdown: fmts["markdown"]}
	if fmts["highlights"] {
		if query == "" {
			return sp, fmt.Errorf("highlights format needs highlights_query (or query)")
		}
		sp.highlightsQuery = query
	}
	if fmts["question"] {
		if question == "" {
			return sp, fmt.Errorf("question format needs question")
		}
		sp.question = question
	}
	if len(sp.highlightsQuery) > maxReadQueryChars || len(sp.question) > maxReadQueryChars {
		return sp, fmt.Errorf("query/question exceeds %d characters", maxReadQueryChars)
	}
	return sp, nil
}

// readSpec derives the spec from a native request. A top-level query is
// shorthand for highlights_query.
func (o *scrapeReq) readSpec() (readSpec, error) {
	q := o.HighlightsQuery
	if q == "" {
		q = o.Query
	}
	return newReadSpec(o.formatSet(), q, o.Question, o.MaxTokens)
}

// apply computes the requested formats over md and merges them into data,
// dropping the full markdown unless it was asked for too.
func (sp readSpec) apply(ctx context.Context, md string, data map[string]any) {
	if !sp.active() {
		return
	}
	opts := fetch.HighlightOptions{Budget: sp.budget}
	if eb := index.EmbedBatchFromEnv(); eb != nil {
		opts.Embed = eb
	}
	if sp.question != "" {
		q := fetch.AnswerQuestion(ctx, md, sp.question, fetch.QuestionOptions{HighlightOptions: opts, Verify: VerifyCitations})
		m := toMap(q)
		if sp.highlightsQuery != "" { // highlights keep the top-level keys
			m["evidence"] = m["highlights"]
			delete(m, "highlights")
			delete(m, "tokens_full")
			delete(m, "tokens_returned")
			delete(m, "tokens_saved")
		}
		merge(data, m)
	}
	if sp.highlightsQuery != "" {
		merge(data, toMap(fetch.ExtractHighlights(ctx, md, sp.highlightsQuery, opts)))
	}
	if sp.firecrawl {
		sp.shapeForFirecrawl(data)
	}
	if !sp.keepMarkdown {
		delete(data, "markdown")
		delete(data, "fit_markdown")
		delete(data, "fitMarkdown")
	}
}

// shapeForFirecrawl reduces highlights to their verbatim strings (v2's
// `highlights: string[]`) and, for a bare question, to just the answer.
func (sp readSpec) shapeForFirecrawl(data map[string]any) {
	if sp.highlightsQuery == "" {
		delete(data, "highlights")
		delete(data, "evidence")
		return
	}
	var hs []fetch.Highlight
	if b, err := json.Marshal(data["highlights"]); err == nil && json.Unmarshal(b, &hs) == nil {
		texts := make([]string, len(hs))
		for i, h := range hs {
			texts[i] = h.Text
		}
		data["highlights"] = texts
	}
}

func toMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

func merge(dst, src map[string]any) {
	for k, v := range src {
		dst[k] = v
	}
}
