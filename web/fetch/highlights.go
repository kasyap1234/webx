package fetch

// highlights.go — the "highlights" read format: verbatim, query-relevant
// passages in document order under a token budget, instead of the whole
// page. The Firecrawl/Exa-style token saver, deterministic and offline;
// an embedding rerank sharpens it when an embedder is configured.

import (
	"context"
	"slices"
)

// DefaultHighlightBudget is the token budget when the caller sets none.
const DefaultHighlightBudget = 2000

// embedRerankPool is how many BM25 leaders the embedder re-scores — one
// batch call, bounded cost regardless of page size.
const embedRerankPool = 32

// minRelativeScore drops passages scoring far below the best match.
const minRelativeScore = 0.2

// Highlight is one verbatim passage with where it came from.
type Highlight struct {
	Text        string  `json:"text"`
	HeadingPath string  `json:"heading_path,omitempty"` // "Guide > Install > Linux"
	Score       float64 `json:"score"`                  // relative within one response
}

// TokenStats is the saving a read format delivers — the number agent
// operators pay for. Tokens are the same ~4 chars/token estimate as
// Document.EstTokens.
type TokenStats struct {
	TokensFull     int `json:"tokens_full"`
	TokensReturned int `json:"tokens_returned"`
	TokensSaved    int `json:"tokens_saved"`
}

// HighlightSet is the result of a highlights read.
type HighlightSet struct {
	Highlights []Highlight `json:"highlights"`
	TokenStats
}

// EmbedFunc embeds a batch of texts; wire index.EmbedBatchFromEnv here.
type EmbedFunc func(ctx context.Context, texts []string) ([][]float32, error)

// HighlightOptions tunes a highlights read.
type HighlightOptions struct {
	Budget int       // max tokens returned; 0 -> DefaultHighlightBudget
	Embed  EmbedFunc // optional semantic rerank; nil = BM25 only
}

// Highlights returns the passages of doc that best answer query, BM25-ranked,
// within budget tokens (0 -> default), in document order.
func Highlights(doc *Document, query string, budget int) []Highlight {
	return ExtractHighlights(context.Background(), doc.Markdown, query, HighlightOptions{Budget: budget}).Highlights
}

// ExtractHighlights is Highlights over raw markdown with options and token
// accounting. No match yields an empty (non-nil) set — the honest answer.
func ExtractHighlights(ctx context.Context, md, query string, o HighlightOptions) HighlightSet {
	if o.Budget <= 0 {
		o.Budget = DefaultHighlightBudget
	}
	full := estTokens(md)
	set := HighlightSet{Highlights: []Highlight{}, TokenStats: TokenStats{TokensFull: full}}

	passages := segmentPassages(md)
	scored := rankPassages(passages, query)
	if o.Embed != nil {
		scored = rerankSemantic(ctx, scored, passages, query, o.Embed)
	}
	chosen := withinBudget(scored, passages, o.Budget)
	slices.SortFunc(chosen, func(a, b scoredPassage) int { return a.idx - b.idx }) // document order

	for _, c := range chosen {
		h := Highlight{Text: c.text, HeadingPath: passages[c.idx].path, Score: round3(c.score)}
		set.Highlights = append(set.Highlights, h)
		set.TokensReturned += estTokens(h.Text)
	}
	set.TokensSaved = max(0, full-set.TokensReturned)
	return set
}

// withinBudget takes passages best-first while they fit. A single top
// passage larger than the whole budget is cut (rune-safe) rather than
// returning nothing; smaller ones that don't fit are skipped so a lesser
// passage can still use the remaining room.
func withinBudget(ranked []scoredPassage, passages []passage, budget int) []scoredPassage {
	var chosen []scoredPassage
	left := budget
	for _, c := range ranked {
		c.text = passages[c.idx].text
		t := estTokens(c.text)
		switch {
		case t <= left:
			chosen = append(chosen, c)
			left -= t
		case len(chosen) == 0:
			c.text = truncateUTF8(c.text, left*4)
			chosen = append(chosen, c)
			left = 0
		}
		if left == 0 {
			break
		}
	}
	return chosen
}

func round3(f float64) float64 { return float64(int(f*1000+0.5)) / 1000 }
