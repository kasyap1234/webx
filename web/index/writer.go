package index

// writer.go — the single writer goroutine. SQLite allows one writer at a
// time, so instead of N fetchers contending on busy_timeout (or serializing
// on a global mutex around Put), every Put enqueues onto one channel and a
// lone goroutine group-commits whatever has accumulated in a single
// transaction. Put still returns only after its row is durable, so callers
// keep the old synchronous semantics, but concurrent callers share fsyncs.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// maxBatch bounds one group commit so a flood of Puts cannot hold the write
// lock (and readers' WAL growth) for unbounded time.
const maxBatch = 128

var headingRe = regexp.MustCompile(`(?m)^#{1,6}\s+(.+)$`)

type writeReq struct {
	url, title, headings, body, hash, etag, lastMod string
	fetchedAt                                       int64
	done                                            chan<- error
}

// Put inserts or replaces a page and returns once it is committed. Headings
// are extracted into a separate, higher-weighted FTS column so section-level
// matches rank well. When an embedder is configured the page is queued for
// asynchronous embedding; failures there never fail the Put.
//
// Re-putting identical content only refreshes fetched_at (no FTS churn, no
// re-embedding).
func (i *Index) Put(ctx context.Context, p Page) error {
	if p.URL == "" {
		return fmt.Errorf("index: put: empty url")
	}
	if i.readOnly {
		return ErrReadOnly
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var headings []string
	for _, m := range headingRe.FindAllStringSubmatch(p.Body, 50) {
		headings = append(headings, m[1])
	}
	fetched := p.FetchedAt
	if fetched.IsZero() {
		fetched = time.Now()
	}
	done := make(chan error, 1)
	req := writeReq{
		url: p.URL, title: p.Title, headings: strings.Join(headings, " | "), body: p.Body,
		hash: contentHash(p.Title, p.Body), etag: p.ETag, lastMod: p.LastModified,
		fetchedAt: fetched.Unix(), done: done,
	}

	i.mu.RLock()
	if i.closed {
		i.mu.RUnlock()
		return ErrClosed
	}
	i.writerOn.Do(func() {
		i.writerWG.Add(1)
		go i.writerLoop()
	})
	select {
	case i.writeCh <- req:
		i.mu.RUnlock()
	case <-ctx.Done():
		i.mu.RUnlock()
		return ctx.Err()
	}
	// The row is already queued: wait for the commit even if ctx fires, so a
	// caller never sees an error for a write that actually lands... but do
	// not hang forever on a cancelled context either.
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func contentHash(title, body string) string {
	h := sha256.New()
	h.Write([]byte(title))
	h.Write([]byte{0})
	h.Write([]byte(body))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (i *Index) writerLoop() {
	defer i.writerWG.Done()
	batch := make([]writeReq, 0, maxBatch)
	for first := range i.writeCh {
		batch = append(batch[:0], first)
	drain:
		for len(batch) < maxBatch {
			select {
			case r, ok := <-i.writeCh:
				if !ok {
					break drain
				}
				batch = append(batch, r)
			default:
				break drain
			}
		}
		i.commitBatch(batch)
	}
}

// commitBatch writes every request in one transaction. A failing row only
// fails itself (statement-level rollback); a failed commit fails them all.
func (i *Index) commitBatch(batch []writeReq) {
	errs := make([]error, len(batch))
	ctx := context.Background()
	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		for _, r := range batch {
			r.done <- err
		}
		return
	}
	idHash := tx.StmtContext(ctx, i.qIDHash)
	upsert := tx.StmtContext(ctx, i.qUpsert)
	touch := tx.StmtContext(ctx, i.qTouch)
	enqueue := tx.StmtContext(ctx, i.qEnqueue)
	enqueueMissing := tx.StmtContext(ctx, i.qEnqueueMissing)

	enqueued := false
	for n, r := range batch {
		var id int64
		var oldHash string
		existed := false
		switch err := idHash.QueryRowContext(ctx, r.url).Scan(&id, &oldHash); {
		case err == nil && oldHash == r.hash:
			if _, errs[n] = touch.ExecContext(ctx, r.fetchedAt, r.etag, r.lastMod, id); errs[n] == nil && i.emb != nil {
				if res, err := enqueueMissing.ExecContext(ctx, id); err == nil {
					if rows, _ := res.RowsAffected(); rows > 0 {
						enqueued = true
					}
				}
			}
			continue
		case err != nil && !errNoRows(err):
			errs[n] = err
			continue
		default:
			existed = err == nil
		}
		if err := upsert.QueryRowContext(ctx, r.url, r.title, r.headings, r.body,
			r.fetchedAt, r.etag, r.lastMod, r.hash).Scan(&id); err != nil {
			errs[n] = err
			continue
		}
		if err == nil {
			// Content changed: the old passages and vectors describe text
			// that no longer exists, so drop them (and the stale ANN graph
			// input) before the document is re-queued.
			if _, derr := tx.ExecContext(ctx, `DELETE FROM chunks WHERE doc_id = ?`, id); derr != nil {
				errs[n] = derr
				continue
			}
			if _, derr := tx.ExecContext(ctx, `DELETE FROM embeddings WHERE doc_id = ?`, id); derr != nil {
				errs[n] = derr
				continue
			}
		}
		if existed {
			// Content changed: the old passages and vectors describe text
			// that no longer exists, so drop them before the document is
			// re-queued, and bump the generation so cached vector sets and
			// the ANN graph are rebuilt.
			if _, derr := tx.ExecContext(ctx, `DELETE FROM chunks WHERE doc_id = ?`, id); derr != nil {
				errs[n] = derr
				continue
			}
			if _, derr := tx.ExecContext(ctx, `DELETE FROM embeddings WHERE doc_id = ?`, id); derr != nil {
				errs[n] = derr
				continue
			}
			if _, derr := tx.ExecContext(ctx,
				`UPDATE meta SET value = CAST(value AS INTEGER) + 1 WHERE key = 'emb_gen'`); derr != nil {
				errs[n] = derr
				continue
			}
		}
		if i.emb != nil {
			if _, err := enqueue.ExecContext(ctx, id); err != nil {
				errs[n] = err
				continue
			}
			enqueued = true
		}
	}
	if err := tx.Commit(); err != nil {
		for n := range errs {
			errs[n] = err
		}
		enqueued = false
	}
	for n, r := range batch {
		r.done <- errs[n]
	}
	if enqueued {
		i.kickEmbed()
	}
}
