package fetch

// passagerank.go — scoring for highlights: BM25 over passages plus a
// phrase-adjacency and term-proximity bonus (a passage with the query words
// together beats one that merely mentions each), and an optional embedding
// cosine blend over the lexical leaders.

import (
	"context"
	"math"
	"slices"
	"strings"
)

type scoredPassage struct {
	idx   int
	score float64
	text  string // set when selected (may be budget-truncated)
}

const (
	bm25K1, bm25B = 1.2, 0.75
	proximityW    = 0.5  // × Σidf(matched) × k/span
	bigramW       = 0.25 // × (idf a + idf b) per query bigram found adjacent
	headingW      = 0.25 // × Σidf of query terms present in the heading path
	semanticW     = 0.5  // weight of cosine in the blended score
)

// queryStop are words that carry no retrieval signal in a question.
var queryStop = map[string]bool{
	"the": true, "and": true, "for": true, "are": true, "was": true, "were": true,
	"is": true, "be": true, "of": true, "to": true, "in": true, "on": true, "at": true,
	"an": true, "or": true, "do": true, "does": true, "did": true, "how": true,
	"what": true, "which": true, "who": true, "when": true, "where": true, "why": true,
	"with": true, "this": true, "that": true, "can": true, "it": true, "as": true, "by": true,
}

// normTerms lowercases and lightly stems (plural -s/-es) so "headers"
// matches "header". Same function on both sides keeps matching symmetric.
func normTerms(s string) []string {
	ts := fitTerms(s)
	for i, t := range ts {
		ts[i] = stemPlural(t)
	}
	return ts
}

func stemPlural(t string) string {
	switch {
	case len(t) > 4 && strings.HasSuffix(t, "ies"):
		return t[:len(t)-3] + "y"
	case len(t) > 4 && strings.HasSuffix(t, "es") && strings.ContainsAny(t[len(t)-3:len(t)-2], "sxz"):
		return t[:len(t)-2]
	case len(t) > 3 && strings.HasSuffix(t, "s") && !strings.HasSuffix(t, "ss"):
		return t[:len(t)-1]
	}
	return t
}

// queryTermsOf returns the query's content terms in order (duplicates kept
// for adjacency) and the distinct set.
func queryTermsOf(query string) (seq []string, uniq []string) {
	for _, t := range normTerms(query) {
		if queryStop[t] {
			continue
		}
		seq = append(seq, t)
		if !slices.Contains(uniq, t) {
			uniq = append(uniq, t)
		}
	}
	return seq, uniq
}

// rankPassages scores every passage against query and returns the matches
// best-first (ties by document order), pruned to minRelativeScore of the
// leader. Passages matching no query term are never returned.
func rankPassages(passages []passage, query string) []scoredPassage {
	seq, uniq := queryTermsOf(query)
	if len(uniq) == 0 || len(passages) == 0 {
		return nil
	}
	toks := make([][]string, len(passages))
	df := make(map[string]int, len(uniq))
	var totalLen int
	for i, p := range passages {
		toks[i] = normTerms(p.text)
		totalLen += len(toks[i])
		seen := map[string]bool{}
		for _, t := range toks[i] {
			if !seen[t] && slices.Contains(uniq, t) {
				seen[t] = true
				df[t]++
			}
		}
	}
	n := float64(len(passages))
	avgLen := math.Max(1, float64(totalLen)/n)
	idf := make(map[string]float64, len(uniq))
	for _, t := range uniq {
		d := float64(df[t])
		idf[t] = math.Log(1 + (n-d+0.5)/(d+0.5))
	}

	var out []scoredPassage
	var best float64
	for i, p := range passages {
		s := scorePassage(toks[i], p.path, seq, uniq, idf, avgLen)
		if s <= 0 {
			continue
		}
		best = math.Max(best, s)
		out = append(out, scoredPassage{idx: i, score: s})
	}
	out = slices.DeleteFunc(out, func(c scoredPassage) bool { return c.score < minRelativeScore*best })
	slices.SortStableFunc(out, byScoreDesc)
	return out
}

func scorePassage(toks []string, path string, seq, uniq []string, idf map[string]float64, avgLen float64) float64 {
	tf := make(map[string]int, len(uniq))
	for _, t := range toks {
		if _, ok := idf[t]; ok {
			tf[t]++
		}
	}
	if len(tf) == 0 {
		return 0
	}
	norm := bm25K1 * (1 - bm25B + bm25B*float64(len(toks))/avgLen)
	var s, matchedIdf float64
	// Sum in query-term order, not map order: float addition is not
	// associative, so a map walk made scores (and ties) vary run to run.
	for _, t := range uniq {
		f, ok := tf[t]
		if !ok {
			continue
		}
		fl := float64(f)
		s += idf[t] * fl * (bm25K1 + 1) / (fl + norm)
		matchedIdf += idf[t]
	}
	if len(tf) >= 2 {
		s += proximityW * matchedIdf * float64(len(tf)) / float64(minWindow(toks, tf))
	}
	s += bigramBonus(toks, seq, idf)
	for _, t := range normTerms(path) {
		if v, ok := idf[t]; ok && slices.Contains(uniq, t) {
			s += headingW * v
		}
	}
	return s
}

// minWindow is the shortest token span containing every term in need —
// the classic minimum-window scan. need must be satisfiable by toks.
func minWindow(toks []string, need map[string]int) int {
	have := make(map[string]int, len(need))
	covered, best := 0, len(toks)+1
	for l, r := 0, 0; r < len(toks); r++ {
		if _, ok := need[toks[r]]; ok {
			if have[toks[r]]++; have[toks[r]] == 1 {
				covered++
			}
		}
		for covered == len(need) {
			best = min(best, r-l+1)
			if _, ok := need[toks[l]]; ok {
				if have[toks[l]]--; have[toks[l]] == 0 {
					covered--
				}
			}
			l++
		}
	}
	return best
}

// bigramBonus rewards each adjacent query word pair that appears adjacent,
// in order, in the passage — "rate limit" beats "limit … rate".
func bigramBonus(toks, seq []string, idf map[string]float64) float64 {
	if len(seq) < 2 {
		return 0
	}
	pairs := make(map[[2]string]struct{}, len(toks))
	for i := 1; i < len(toks); i++ {
		pairs[[2]string{toks[i-1], toks[i]}] = struct{}{}
	}
	var b float64
	for i := 1; i < len(seq); i++ {
		if _, ok := pairs[[2]string{seq[i-1], seq[i]}]; ok {
			b += bigramW * (idf[seq[i-1]] + idf[seq[i]])
		}
	}
	return b
}

// rerankSemantic blends cosine(query, passage) into the lexical leaders.
// Any embedder failure keeps the BM25 order — highlights never fail on it.
func rerankSemantic(ctx context.Context, ranked []scoredPassage, passages []passage, query string, embed EmbedFunc) []scoredPassage {
	if len(ranked) < 2 {
		return ranked
	}
	pool := ranked[:min(len(ranked), embedRerankPool)]
	texts := make([]string, 0, len(pool)+1)
	texts = append(texts, query)
	for _, c := range pool {
		texts = append(texts, truncateUTF8(passages[c.idx].text, 1500))
	}
	vecs, err := embed(ctx, texts)
	if err != nil || len(vecs) != len(texts) {
		return ranked
	}
	top := pool[0].score
	out := make([]scoredPassage, len(pool))
	for i, c := range pool {
		cos := math.Max(0, cosineF32(vecs[0], vecs[i+1]))
		out[i] = scoredPassage{idx: c.idx, score: (1-semanticW)*c.score/top + semanticW*cos}
	}
	slices.SortStableFunc(out, byScoreDesc)
	return out
}

// byScoreDesc orders best-first, ties by document order.
func byScoreDesc(a, b scoredPassage) int {
	switch {
	case a.score > b.score:
		return -1
	case a.score < b.score:
		return 1
	}
	return a.idx - b.idx
}
