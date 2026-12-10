// Package index is webx's own search index: a single SQLite file holding a
// full-text FTS5 corpus of crawled docs pages, optionally with embeddings for
// hybrid semantic search. This is what makes `webx search` ours rather than a
// pure wrapper over upstream engines. See schema.go for the on-disk layout.
package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// ErrClosed is returned by writes issued after Close.
var ErrClosed = errors.New("index: closed")

// ErrReadOnly is returned by writes on an index opened read-only.
var ErrReadOnly = errors.New("index: opened read-only")

// OpenOptions tunes OpenWith.
type OpenOptions struct {
	// ReadOnly opens the file with SQLite mode=ro: a missing file is an
	// error (nothing is created), no schema migration runs, and every write
	// fails. Readers (search, query, doctor) use it so merely looking at an
	// index can never change its bytes.
	ReadOnly bool
}

// Index is a SQLite FTS5-backed page index. It is safe for concurrent use:
// reads run on the connection pool, writes are funnelled through a single
// group-committing writer goroutine, embeddings through an async queue.
type Index struct {
	db   *sql.DB
	path string
	emb  *embedder // nil unless WEBX_EMBED_MODEL is set

	readOnly bool // opened with OpenOptions.ReadOnly: no schema work, no writes

	// Prepared once, reused for the life of the Index.
	qEmbGen, qGet, qLastFetched, qIDHash, qUpsert, qTouch, qEnqueue, qEnqueueMissing *sql.Stmt

	mu       sync.RWMutex // guards closed and the writer channel
	closed   bool
	writeCh  chan writeReq
	writerWG sync.WaitGroup
	writerOn sync.Once

	eq embedState // async embedding queue (embedq.go)
	vsCache
}

// Hit is one index lookup result.
type Hit struct {
	URL     string
	Title   string
	Snippet string
	Score   float64 // bm25 (lower is better in sqlite; negated on return)
}

// DefaultPath is ~/.webx/index.db — one file holds the whole local index.
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "webx-index.db"
	}
	return filepath.Join(home, ".webx", "index.db")
}

// ConfiguredPath is Settings.DB, else DefaultPath.
func ConfiguredPath() string {
	if p := current().DB; p != "" {
		return p
	}
	return DefaultPath()
}

// Exists reports whether an index file is present at path.
func Exists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && st.Size() > 0
}

// collNameRe keeps collection names filesystem-safe — one word, no paths.
var collNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// PathFor resolves a named collection to its index file — "" means the
// default corpus (Settings.DB or ~/.webx/index.db); "docs" maps to
// ~/.webx/index-docs.db alongside it. Invalid names fall back to the
// default so a flag typo can't write somewhere unexpected.
func PathFor(collection string) string {
	if collection == "" || !collNameRe.MatchString(collection) {
		return ConfiguredPath()
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "webx-index-" + collection + ".db"
	}
	return filepath.Join(home, ".webx", "index-"+collection+".db")
}

// Open opens or creates the index at path, migrating a v1 file in place.
// Close never flushes the embedding queue; indexing paths call FlushAndClose.
func Open(path string) (*Index, error) {
	return OpenWith(path, OpenOptions{})
}

// OpenWith is Open with options; see OpenOptions.
func OpenWith(path string, opt OpenOptions) (*Index, error) {
	if !opt.ReadOnly {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	conn := dsn(path)
	if opt.ReadOnly {
		conn = dsnReadOnly(path)
	}
	db, err := sql.Open("sqlite", conn)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if opt.ReadOnly {
		var ver int
		if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil {
			db.Close()
			return nil, fmt.Errorf("open read-only: %w", err)
		}
		if ver < SchemaVersion {
			db.Close()
			return nil, fmt.Errorf("open read-only: %s needs migration (open it for writing once)", path)
		}
	} else if err := initSchema(ctx, db, path); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	idx := &Index{db: db, path: path, readOnly: opt.ReadOnly, emb: newEmbedder(), writeCh: make(chan writeReq, 256)}
	idx.eq.init()
	if err := idx.prepare(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("prepare statements: %w", err)
	}
	return idx, nil
}

func (i *Index) prepare(ctx context.Context) (err error) {
	prep := func(dst **sql.Stmt, q string) {
		if err == nil {
			*dst, err = i.db.PrepareContext(ctx, q)
		}
	}
	prep(&i.qEmbGen, `SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'emb_gen'`)
	prep(&i.qGet, `SELECT url, title, body, fetched_at FROM docs WHERE url = ?`)
	prep(&i.qLastFetched, `SELECT fetched_at FROM docs WHERE url = ?`)
	prep(&i.qIDHash, `SELECT id, hash FROM docs WHERE url = ?`)
	prep(&i.qUpsert, `
		INSERT INTO docs(url, title, headings, body, fetched_at, etag, last_modified, hash)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(url) DO UPDATE SET
			title = excluded.title, headings = excluded.headings, body = excluded.body,
			fetched_at = excluded.fetched_at, etag = excluded.etag,
			last_modified = excluded.last_modified, hash = excluded.hash
		RETURNING id`)
	prep(&i.qTouch, `UPDATE docs SET fetched_at = ?, etag = ?, last_modified = ? WHERE id = ?`)
	prep(&i.qEnqueue, `INSERT OR REPLACE INTO embed_queue(doc_id, attempts, last_error, next_try) VALUES (?, 0, '', 0)`)
	// Unchanged content still gets queued when it has no vectors yet (an
	// embedder configured after the page was first indexed).
	prep(&i.qEnqueueMissing, `
		INSERT OR IGNORE INTO embed_queue(doc_id)
		SELECT ?1 WHERE NOT EXISTS (SELECT 1 FROM embeddings WHERE doc_id = ?1)`)
	return err
}

// Close drains pending writes, cancels the embedding worker (anything still
// queued stays recorded in embed_queue and is retried by a later indexing
// run) and closes the database. It never flushes the embedding queue or
// otherwise writes, so it is safe on files that must stay byte-identical (docs
// packs) and returns promptly even when the embedding endpoint is down.
func (i *Index) Close() error {
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		return nil
	}
	i.closed = true
	close(i.writeCh)
	i.mu.Unlock()
	i.writerWG.Wait()

	i.stopEmbedWorker()
	for _, s := range []*sql.Stmt{i.qEmbGen, i.qGet, i.qLastFetched, i.qIDHash, i.qUpsert, i.qTouch, i.qEnqueue, i.qEnqueueMissing} {
		if s != nil {
			s.Close()
		}
	}
	return i.db.Close()
}

// FlushAndClose embeds whatever is queued (bounded by
// ctx), then closes. It is for indexing/build paths only; the flush error, if
// any, is returned alongside a still-completed Close (queued documents stay
// recorded for retry).
func (i *Index) FlushAndClose(ctx context.Context) error {
	ferr := i.Flush(ctx)
	if cerr := i.Close(); ferr == nil {
		ferr = cerr
	}
	return ferr
}

// ListHost returns up to limit pages under host, ordered by URL — the raw
// material for a whole-site llms.txt. Both schemes are served by range scans
// of the UNIQUE url index.
func (i *Index) ListHost(ctx context.Context, host string, limit int) ([]Page, error) {
	if limit <= 0 {
		limit = 500
	}
	const top = "\U0010FFFF"
	rows, err := i.db.QueryContext(ctx, `
		SELECT url, title, body, fetched_at FROM docs
		WHERE (url >= ?1 AND url < ?1 || ?3) OR (url >= ?2 AND url < ?2 || ?3)
		ORDER BY url LIMIT ?4`,
		"https://"+host, "http://"+host, top, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Page
	for rows.Next() {
		var p Page
		var ts int64
		if err := rows.Scan(&p.URL, &p.Title, &p.Body, &ts); err != nil {
			return nil, err
		}
		p.FetchedAt = time.Unix(ts, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// Page is one indexed document.
type Page struct {
	URL       string
	Title     string
	Body      string // markdown text
	FetchedAt time.Time

	// Optional validators for conditional re-fetching (stored, not interpreted).
	ETag         string
	LastModified string
}

// DeleteOlderThan removes pages last fetched before cutoff. Triggers drop
// their FTS entries, chunks, embeddings and queue rows in the same
// transaction. Returns rows deleted.
func (i *Index) DeleteOlderThan(ctx context.Context, cutoff time.Time) (int, error) {
	res, err := i.db.ExecContext(ctx, `DELETE FROM docs WHERE fetched_at < ?`, cutoff.Unix())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// Vacuum rebuilds the database file — reclaim space after a big GC.
func (i *Index) Vacuum(ctx context.Context) error {
	_, err := i.db.ExecContext(ctx, `VACUUM`)
	return err
}

// Stats reports basic index counts.
func (i *Index) Stats(ctx context.Context) (pages int, err error) {
	err = i.db.QueryRowContext(ctx, `SELECT count(*) FROM docs`).Scan(&pages)
	return
}

// SchemaVersion reports the on-disk PRAGMA user_version (the package's
// SchemaVersion after a successful Open).
func (i *Index) SchemaVersion(ctx context.Context) (v int, err error) {
	err = i.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v)
	return
}

// Get returns a stored page by URL — for diffing current content against
// what the index saw last. Tries trailing-slash and www variants since
// sites canonicalize inconsistently. Each probe is a seek on the UNIQUE index.
func (i *Index) Get(ctx context.Context, u string) (*Page, error) {
	var p Page
	var ts int64
	var err error
	for _, v := range urlVariants(u) {
		err = i.qGet.QueryRowContext(ctx, v).Scan(&p.URL, &p.Title, &p.Body, &ts)
		if err == nil {
			p.FetchedAt = time.Unix(ts, 0)
			return &p, nil
		}
	}
	return nil, err
}

func urlVariants(u string) []string {
	if strings.HasSuffix(u, "/") {
		return []string{u, strings.TrimSuffix(u, "/")}
	}
	return []string{u, u + "/"}
}

// LastFetched reports when a URL was last indexed — zero time if unknown.
func (i *Index) LastFetched(ctx context.Context, u string) time.Time {
	var ts int64
	if err := i.qLastFetched.QueryRowContext(ctx, u).Scan(&ts); err != nil {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

// Fresh reports whether a URL was indexed within ttl — used to skip pages
// that don't need re-crawling yet.
func (i *Index) Fresh(ctx context.Context, u string, ttl time.Duration) bool {
	if ttl <= 0 {
		return false
	}
	return time.Since(i.LastFetched(ctx, u)) < ttl
}
