package index

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
)

// QuerySemantic fuses the FTS bm25 list with cosine similarity over stored
// embeddings via reciprocal rank fusion (k=60) — Exa-style neural search over
// the private corpus, no external index needed. Chunk granularity aggregates
// to per-URL max so a page's best passage ranks it.
//
// The vector side uses the persisted HNSW graph when one is current (see
// BuildANN) and otherwise the exact parallel scan, which is fast to roughly
// 10⁵–10⁶ chunks; there is no hard cap, only the scan's linear cost.
func (i *Index) QuerySemantic(ctx context.Context, query string, limit int) ([]Hit, error) {
	if i.emb == nil {
		return nil, fmt.Errorf("semantic search needs WEBX_EMBED_MODEL (+optional WEBX_EMBED_BASE/WEBX_EMBED_KEY)")
	}
	if limit <= 0 {
		limit = 10
	}
	if err := i.checkModel(ctx); err != nil {
		return nil, err
	}
	vs, err := i.vectors(ctx)
	if err != nil {
		return nil, err
	}

	// URL -> best chunk (text) in rank order.
	type vecHit struct {
		url, title, text string
	}
	var vecHits []vecHit
	if vs.n > 0 {
		qv, err := i.emb.embed(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("embed query: %w", err)
		}
		if len(qv) != vs.dim {
			return nil, fmt.Errorf("query embedding has %d dims but the corpus has %d — re-index with the current WEBX_EMBED_MODEL", len(qv), vs.dim)
		}
		q := normalized(qv)
		// Over-fetch chunks: several chunks of one page collapse to one hit.
		want := max(limit*3*4, 64)
		var top []scored
		if vs.ann != nil {
			top = vs.ann.search(q, want, hnswEfSearch)
		} else {
			top = vs.topK(q, want)
		}
		seen := make(map[int64]bool, limit*3)
		for _, h := range top {
			doc := vs.docIDs[h.idx]
			if seen[doc] {
				continue // best chunk of this page already taken
			}
			seen[doc] = true
			var vh vecHit
			err := i.db.QueryRowContext(ctx, `
				SELECT d.url, d.title, coalesce((SELECT text FROM chunks WHERE doc_id = d.id AND seq = ?), '')
				FROM docs d WHERE d.id = ?`, vs.seqs[h.idx], doc).Scan(&vh.url, &vh.title, &vh.text)
			if err == sql.ErrNoRows {
				continue // deleted since the snapshot
			}
			if err != nil {
				return nil, err
			}
			vecHits = append(vecHits, vh)
			if len(vecHits) >= limit*3 {
				break
			}
		}
	}

	// RRF over the two ranked lists.
	const k = 60.0
	rrf := map[string]float64{}
	snippets := map[string]string{}
	titles := map[string]string{}
	for rank, v := range vecHits {
		rrf[v.url] += 1 / (k + float64(rank) + 1)
		titles[v.url] = v.title
		if v.text != "" {
			snippets[v.url] = v.text // chunk text = the matching passage
		}
	}
	lexical, _ := i.Query(ctx, query, limit*3)
	for rank, h := range lexical {
		rrf[h.URL] += 1 / (k + float64(rank) + 1)
		titles[h.URL] = h.Title
		if h.Snippet != "" {
			if _, has := snippets[h.URL]; !has {
				snippets[h.URL] = h.Snippet
			}
		}
	}
	urls := make([]string, 0, len(rrf))
	for u := range rrf {
		urls = append(urls, u)
	}
	sort.Slice(urls, func(a, b int) bool {
		if rrf[urls[a]] != rrf[urls[b]] {
			return rrf[urls[a]] > rrf[urls[b]]
		}
		return urls[a] < urls[b]
	})
	if len(urls) > limit {
		urls = urls[:limit]
	}

	hits := make([]Hit, 0, len(urls))
	for _, u := range urls {
		h := Hit{URL: u, Title: titles[u], Score: rrf[u], Snippet: snippets[u]}
		if h.Snippet == "" {
			var body string
			if err := i.db.QueryRowContext(ctx, `SELECT substr(body, 1, 240) FROM docs WHERE url = ?`, u).Scan(&body); err == nil {
				h.Snippet = body
			} else if err != sql.ErrNoRows {
				return nil, err
			}
		}
		hits = append(hits, h)
	}
	return hits, nil
}
