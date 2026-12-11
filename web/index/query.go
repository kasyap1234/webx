package index

import (
	"context"
	"database/sql"
	"strings"
)

// stopwords are dropped before widening — an OR over "a", "is", "the" would
// match every page in the corpus and flood the fused ranking with noise.
// (Lucene's standard English list + question words.)
var stopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "but": true, "by": true, "for": true, "if": true, "in": true,
	"into": true, "is": true, "it": true, "no": true, "not": true, "of": true,
	"on": true, "or": true, "such": true, "that": true, "the": true,
	"their": true, "then": true, "there": true, "these": true, "they": true,
	"to": true, "was": true, "will": true, "with": true,
	"what": true, "how": true, "why": true, "when": true, "where": true,
	"which": true, "who": true, "do": true, "does": true, "did": true,
	"can": true, "could": true, "i": true, "me": true, "my": true, "you": true,
}

// IsStopword reports whether w is a query-noise term — shared with the
// search package's coverage scoring so "to"/"time" can't earn relevance.
func IsStopword(w string) bool { return stopwords[w] }

func contentTerms(query string) []string {
	var terms []string
	for t := range strings.FieldsSeq(query) {
		if !stopwords[strings.ToLower(t)] {
			terms = append(terms, t)
		}
	}
	return terms
}

// Query runs an FTS5 MATCH: content terms AND'd first, widening to OR when
// precision starves recall. Weights: title 10, headings 5, body 1.
func (i *Index) Query(ctx context.Context, query string, limit int) ([]Hit, error) {
	terms := contentTerms(query)
	if len(terms) == 0 {
		// Pure-stopword query — a phrase match is the only honest attempt.
		phrase := `"` + strings.ReplaceAll(strings.TrimSpace(query), `"`, `""`) + `"`
		return i.runQuery(ctx, phrase, limit)
	}
	match := matchExpr(terms, " AND ")
	hits, err := i.runQuery(ctx, match, limit)
	if err != nil {
		return nil, err
	}
	if len(hits) < limit/2 && len(terms) > 1 {
		if wider, werr := i.runQuery(ctx, matchExpr(terms, " OR "), limit); werr == nil && len(wider) > len(hits) {
			hits = filterWeakOR(wider, terms, 6)
		}
	}
	return hits, nil
}

// filterWeakOR drops OR-widened hits that matched too few content terms —
// a page mentioning one of six query words is noise, not recall. The bar
// scales with query size: 2/6+ matches is junk fusion bait. Keeps at most
// cap hits.
func filterWeakOR(hits []Hit, terms []string, cap int) []Hit {
	minTerms := 2
	switch {
	case len(terms) < 3:
		minTerms = 1
	case len(terms) >= 5:
		minTerms = 3
	}
	// Long terms are the query's distinguishing vocabulary — 7+ char English
	// words are almost never function words. A hit matching only short
	// terms ("french"+"end" on a French-Revolution query) is noise even at
	// the coverage bar, so require ≥1 long-term match when the query has any.
	var longTerms []string
	for _, t := range terms {
		if len(t) >= 7 {
			longTerms = append(longTerms, strings.ToLower(t))
		}
	}
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		matched := 0
		longMatched := len(longTerms) == 0
		corpus := strings.ToLower(h.Title + " " + h.Snippet)
		for _, t := range terms {
			lt := strings.ToLower(t)
			if strings.Contains(corpus, lt) {
				matched++
				if !longMatched && len(t) >= 7 {
					longMatched = true
				}
			}
		}
		if matched >= minTerms && longMatched {
			out = append(out, h)
			if len(out) >= cap {
				break
			}
		}
	}
	return out
}

func matchExpr(terms []string, joiner string) string {
	q := make([]string, len(terms))
	for i, t := range terms {
		q[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
	}
	return strings.Join(q, joiner)
}

// runQuery executes one FTS5 MATCH. The external-content FTS table supplies
// rowids; url/title come from docs by primary key and snippet() reads the
// body column from the content table.
func (i *Index) runQuery(ctx context.Context, match string, limit int) ([]Hit, error) {
	rows, err := i.db.QueryContext(ctx, `
		SELECT d.url, d.title,
		       snippet(docs_fts, 2, '', '', '…', 40) AS snip,
		       bm25(docs_fts, 10.0, 5.0, 1.0) AS score
		FROM docs_fts
		JOIN docs d ON d.id = docs_fts.rowid
		WHERE docs_fts MATCH ?
		ORDER BY score
		LIMIT ?`, match, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.URL, &h.Title, &h.Snippet, &h.Score); err != nil {
			return nil, err
		}
		h.Score = -h.Score // bm25 in sqlite: lower = better; flip so higher wins
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// errNoRows reports sql.ErrNoRows without every caller importing database/sql.
func errNoRows(err error) bool { return err == sql.ErrNoRows }
