package index

// embedq.go — the asynchronous embedding pipeline.
//
// Put commits the page and records it in the durable embed_queue table; a
// background worker drains the queue in rounds, packing chunks from several
// documents into one /v1/embeddings call (embedBatchTexts inputs per request).
// Transient failures are retried inside the call with backoff; a round that
// still fails records attempts, last_error and a next_try with exponential
// backoff on each affected document, so nothing is silently missing: failures
// are visible through EmbedStatus and retried by the worker, by Flush, or on
// the next run (the queue lives in the database file).

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"github.com/kasyap1234/webx/web/fetch"
)

const (
	maxChunksPerPage   = 12 // long docs rarely have their best signal past the first dozen chunks
	embedDocsPerRound  = 16 // documents claimed per worker round
	embedBatchTexts    = 32 // inputs per /v1/embeddings request
	embedScanInterval  = 20 * time.Second
	maxEmbedBackoff    = time.Hour
	embedChunkMaxBytes = 2000 // what the model sees per chunk
	embedExcerptBytes  = 800  // what is stored for snippets
	embedPageMaxBytes  = 6000
)

// queueBackoffBase is the retry delay after the first failure (var for tests).
var queueBackoffBase = 30 * time.Second

func queueBackoff(attempts int) time.Duration {
	d := queueBackoffBase << min(max(attempts-1, 0), 12)
	return min(d, maxEmbedBackoff)
}

type embedState struct {
	mu        sync.Mutex // one embedding round at a time (worker vs Flush)
	startOnce sync.Once
	stopOnce  sync.Once
	wake      chan struct{}
	stop      chan struct{}
	wg        sync.WaitGroup
}

func (e *embedState) init() {
	e.wake = make(chan struct{}, 1)
	e.stop = make(chan struct{})
}

// EmbedStatus summarizes the embedding backlog.
type EmbedStatus struct {
	Pending   int    // queued, never attempted yet
	Failed    int    // attempted at least once and still queued for retry
	LastError string // most recent failure, if any
}

// EmbedStatus reports how many documents await embedding.
func (i *Index) EmbedStatus(ctx context.Context) (EmbedStatus, error) {
	var s EmbedStatus
	err := i.db.QueryRowContext(ctx, `
		SELECT coalesce(sum(attempts = 0), 0), coalesce(sum(attempts > 0), 0) FROM embed_queue`).
		Scan(&s.Pending, &s.Failed)
	if err != nil {
		return s, err
	}
	if s.Failed > 0 {
		_ = i.db.QueryRowContext(ctx,
			`SELECT last_error FROM embed_queue WHERE attempts > 0 ORDER BY next_try DESC LIMIT 1`).Scan(&s.LastError)
	}
	return s, nil
}

// kickEmbed starts the worker (once) and wakes it.
func (i *Index) kickEmbed() {
	if i.emb == nil {
		return
	}
	i.eq.startOnce.Do(func() {
		i.eq.wg.Add(1)
		go i.embedWorker()
	})
	select {
	case i.eq.wake <- struct{}{}:
	default:
	}
}

func (i *Index) stopEmbedWorker() {
	i.eq.stopOnce.Do(func() { close(i.eq.stop) })
	i.eq.wg.Wait()
}

func (i *Index) embedWorker() {
	defer i.eq.wg.Done()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-i.eq.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	tick := time.NewTicker(embedScanInterval)
	defer tick.Stop()
	commitFails := 0
	for {
		for {
			ok, failed, cerr := i.embedRound(ctx, false)
			if ctx.Err() != nil {
				return
			}
			if cerr != nil {
				// The database refused the round's commit (locked, disk
				// full…): retrying immediately would spin, so back off.
				commitFails++
				if !sleep(ctx, queueBackoff(commitFails)) {
					return
				}
				break
			}
			commitFails = 0
			if ok+failed == 0 {
				break
			}
		}
		select {
		case <-i.eq.wake:
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// Flush processes the embedding queue now, ignoring retry backoff, until it
// is empty or no further progress is possible. It returns an error naming the
// backlog when documents remain (they stay queued and are retried later).
func (i *Index) Flush(ctx context.Context) error {
	if i.emb == nil {
		return nil
	}
	// Seed the queue with documents that have no vectors yet (embedder added
	// after the corpus was built).
	if _, err := i.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO embed_queue(doc_id)
		SELECT id FROM docs WHERE NOT EXISTS (SELECT 1 FROM embeddings e WHERE e.doc_id = docs.id)`); err != nil {
		return err
	}
	for ctx.Err() == nil {
		ok, failed, cerr := i.embedRound(ctx, true)
		if cerr != nil || ok+failed == 0 || ok == 0 {
			break
		}
	}
	st, err := i.EmbedStatus(ctx)
	if err != nil {
		return err
	}
	if n := st.Pending + st.Failed; n > 0 {
		return fmt.Errorf("index: %d document(s) still awaiting embedding (%d failed; last error: %s)",
			n, st.Failed, st.LastError)
	}
	return ctx.Err()
}

type claimedDoc struct {
	id          int64
	title, body string
	hash        string
}

type chunkSpec struct {
	seq       int
	embedText string // heading path + text, capped — what the model sees
	excerpt   string // stored for snippet display; also the reuse key
}

// chunkSpecs splits a document into the units that get one vector each.
func chunkSpecs(title, body string) []chunkSpec {
	if !chunkMode() {
		return []chunkSpec{{seq: 0, embedText: TruncateUTF8(title+"\n"+body, embedPageMaxBytes)}}
	}
	chunks := fetch.ChunkMarkdown(body)
	if len(chunks) > maxChunksPerPage {
		chunks = chunks[:maxChunksPerPage]
	}
	specs := make([]chunkSpec, len(chunks))
	for n, c := range chunks {
		specs[n] = chunkSpec{
			seq:       n + 1,
			embedText: TruncateUTF8(c.HeadingPath+"\n"+c.Text, embedChunkMaxBytes),
			excerpt:   TruncateUTF8(c.Text, embedExcerptBytes),
		}
	}
	return specs
}

type storedVec struct {
	dim   int
	scale float64
	vec   []byte
}

// pendingText is one input awaiting a vector in the current round.
type pendingText struct {
	doc, spec int // indexes into docs / specs
	text      string
}

// embedRound claims up to embedDocsPerRound due documents, embeds their
// changed chunks in cross-document batches, and commits the outcome in one
// transaction. It returns how many documents succeeded and how many failed, plus the
// error when the claim or the commit itself failed.
func (i *Index) embedRound(ctx context.Context, force bool) (ok, failed int, commitErr error) {
	i.eq.mu.Lock()
	defer i.eq.mu.Unlock()

	docs, err := i.claim(ctx, force)
	if err != nil || len(docs) == 0 {
		return 0, 0, err
	}
	specs := make([][]chunkSpec, len(docs))
	vecs := make([]map[int]storedVec, len(docs)) // spec idx -> vector (reused or fresh)
	var todo []pendingText
	for d, doc := range docs {
		specs[d] = chunkSpecs(doc.title, doc.body)
		vecs[d] = make(map[int]storedVec, len(specs[d]))
		prev := i.storedVecs(ctx, doc.id)
		for s, sp := range specs[d] {
			if v, hit := prev[sp.excerpt]; hit && sp.excerpt != "" {
				vecs[d][s] = v
				continue
			}
			todo = append(todo, pendingText{d, s, sp.embedText})
		}
	}

	failedDoc := make([]error, len(docs))
	buf := make([]int8, 0, 4096)
	for lo := 0; lo < len(todo); lo += embedBatchTexts {
		batch := todo[lo:min(lo+embedBatchTexts, len(todo))]
		texts := make([]string, len(batch))
		for n, p := range batch {
			texts[n] = p.text
		}
		out, err := i.emb.embedBatch(ctx, texts)
		if err != nil {
			for _, p := range batch {
				failedDoc[p.doc] = err
			}
			continue
		}
		for n, p := range batch {
			v := out[n]
			if cap(buf) < len(v) {
				buf = make([]int8, len(v))
			}
			q := buf[:len(v)]
			scale := quantizeInto(q, v)
			vecs[p.doc][p.spec] = storedVec{len(v), float64(scale), i8ToBlob(q)}
		}
	}
	if err := i.commitEmbeds(ctx, docs, specs, vecs, failedDoc); err != nil {
		return 0, len(docs), err
	}
	for _, e := range failedDoc {
		if e != nil {
			failed++
		} else {
			ok++
		}
	}
	return ok, failed, nil
}

// claim selects documents whose retry time has come (all of them when
// forced), never-attempted first.
func (i *Index) claim(ctx context.Context, force bool) ([]claimedDoc, error) {
	rows, err := i.db.QueryContext(ctx, `
		SELECT d.id, d.title, d.body, d.hash
		FROM embed_queue q JOIN docs d ON d.id = q.doc_id
		WHERE ?1 OR q.next_try <= ?2
		ORDER BY q.attempts, q.doc_id
		LIMIT ?3`, force, time.Now().Unix(), embedDocsPerRound)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []claimedDoc
	for rows.Next() {
		var d claimedDoc
		if err := rows.Scan(&d.id, &d.title, &d.body, &d.hash); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// storedVecs returns the doc's existing chunk vectors keyed by excerpt text,
// so a re-indexed page after a small edit only re-embeds changed chunks.
func (i *Index) storedVecs(ctx context.Context, docID int64) map[string]storedVec {
	rows, err := i.db.QueryContext(ctx, `
		SELECT c.text, e.dim, e.scale, e.vec
		FROM chunks c JOIN embeddings e ON e.doc_id = c.doc_id AND e.seq = c.seq
		WHERE c.doc_id = ?`, docID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]storedVec{}
	for rows.Next() {
		var text string
		var v storedVec
		if rows.Scan(&text, &v.dim, &v.scale, &v.vec) == nil {
			out[text] = v
		}
	}
	return out
}

// commitEmbeds writes the round's results in one transaction: replaced
// vectors for successes, backoff bookkeeping for failures. A document whose
// content changed while it was being embedded (hash mismatch) is left queued
// so the newer content gets embedded on the next round.
func (i *Index) commitEmbeds(ctx context.Context, docs []claimedDoc, specs [][]chunkSpec,
	vecs []map[int]storedVec, failedDoc []error) error {

	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now()
	changed := false
	for d, doc := range docs {
		if failedDoc[d] != nil {
			if _, err := tx.ExecContext(ctx, `
				UPDATE embed_queue SET attempts = attempts + 1, last_error = ?,
				       next_try = ? + ?
				WHERE doc_id = ?`,
				TruncateUTF8(failedDoc[d].Error(), 300), now.Unix(),
				int64(queueBackoff(1+attemptsOf(ctx, tx, doc.id)).Seconds()), doc.id); err != nil {
				return err
			}
			continue
		}
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT hash FROM docs WHERE id = ?`, doc.id).Scan(&current); err != nil || current != doc.hash {
			continue // doc deleted or rewritten meanwhile: stays queued (or vanished with its row)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE doc_id = ?`, doc.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM embeddings WHERE doc_id = ?`, doc.id); err != nil {
			return err
		}
		for s, sp := range specs[d] {
			v, have := vecs[d][s]
			if !have {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO chunks(doc_id, seq, text) VALUES (?,?,?)`,
				doc.id, sp.seq, sp.excerpt); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO embeddings(doc_id, seq, dim, scale, vec) VALUES (?,?,?,?,?)`,
				doc.id, sp.seq, v.dim, v.scale, v.vec); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM embed_queue WHERE doc_id = ?`, doc.id); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		if _, err := tx.ExecContext(ctx,
			`UPDATE meta SET value = CAST(value AS INTEGER) + 1 WHERE key = 'emb_gen'`); err != nil {
			return err
		}
		i.stampModel(ctx, tx)
	}
	return tx.Commit()
}

func attemptsOf(ctx context.Context, tx *sql.Tx, id int64) int {
	var n int
	_ = tx.QueryRowContext(ctx, `SELECT attempts FROM embed_queue WHERE doc_id = ?`, id).Scan(&n)
	return n
}
