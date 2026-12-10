package index

// schema.go — Index v2 schema, connection pragmas and the one-time
// migration from the v1 layout (a single FTS5 `pages` table + `embeds`).
//
// v2 layout (PRAGMA user_version = 2):
//
//	docs        one row per URL; url is UNIQUE, so every lookup is an index seek
//	docs_fts    external-content FTS5 over docs(title, headings, body); kept in
//	            sync by triggers, so the text is stored exactly once
//	chunks      per-doc passage text shown as semantic snippets
//	embeddings  per-chunk L2-normalized int8 vectors + scale (see vec.go)
//	embed_queue docs awaiting (or failing) embedding; survives crashes
//	ann         persisted HNSW graph (see hnsw.go)
//	meta        key/value: embed model, embed mode, corpus generation

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
)

// SchemaVersion is the PRAGMA user_version written by this package.
const SchemaVersion = 2

// dsn builds the connection string. Pragmas apply to every pooled connection:
//
//	WAL + synchronous=NORMAL  durable across app crashes, one fsync per checkpoint
//	busy_timeout              wait for the single writer instead of SQLITE_BUSY
//	temp_store=MEMORY         sorts/ORDER BY never touch disk
//	cache_size=-16384         16 MiB page cache per connection
//	mmap_size=256 MiB         page reads served from the OS cache without copies
//	_txlock=immediate         write transactions take the lock up front (no
//	                          deadlock-prone read->write upgrade under load)
func dsn(path string) string {
	q := url.Values{}
	for _, p := range []string{
		"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(NORMAL)",
		"temp_store(MEMORY)", "cache_size(-16384)", "mmap_size(268435456)",
	} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	return path + "?" + q.Encode()
}

// dsnReadOnly is the connection string for OpenOptions.ReadOnly. SQLite only
// honors mode=ro in a "file:" URI; journal_mode and synchronous are omitted
// because setting them can need a write, and query_only is belt and braces.
func dsnReadOnly(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	u := url.URL{Scheme: "file", Path: abs}
	q := url.Values{}
	q.Set("mode", "ro")
	for _, p := range []string{
		"busy_timeout(10000)", "query_only(1)",
		"temp_store(MEMORY)", "cache_size(-16384)", "mmap_size(268435456)",
	} {
		q.Add("_pragma", p)
	}
	return u.String() + "?" + q.Encode()
}

const schemaV2 = `
CREATE TABLE IF NOT EXISTS docs(
	id            INTEGER PRIMARY KEY,
	url           TEXT NOT NULL UNIQUE,
	title         TEXT NOT NULL DEFAULT '',
	headings      TEXT NOT NULL DEFAULT '',
	body          TEXT NOT NULL DEFAULT '',
	fetched_at    INTEGER NOT NULL DEFAULT 0,
	etag          TEXT NOT NULL DEFAULT '',
	last_modified TEXT NOT NULL DEFAULT '',
	hash          TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS docs_fetched_at ON docs(fetched_at);

CREATE VIRTUAL TABLE IF NOT EXISTS docs_fts USING fts5(
	title, headings, body,
	content = 'docs', content_rowid = 'id',
	tokenize = 'porter unicode61', prefix = '2 3'
);

CREATE TABLE IF NOT EXISTS meta(
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL DEFAULT ''
);
INSERT OR IGNORE INTO meta(key, value) VALUES ('emb_gen', '0');

CREATE TABLE IF NOT EXISTS chunks(
	doc_id INTEGER NOT NULL,
	seq    INTEGER NOT NULL,
	text   TEXT NOT NULL,
	PRIMARY KEY (doc_id, seq)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS embeddings(
	doc_id INTEGER NOT NULL,
	seq    INTEGER NOT NULL,
	dim    INTEGER NOT NULL,
	scale  REAL NOT NULL,
	vec    BLOB NOT NULL,
	PRIMARY KEY (doc_id, seq)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS embed_queue(
	doc_id     INTEGER PRIMARY KEY,
	attempts   INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	next_try   INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS ann(
	id    INTEGER PRIMARY KEY CHECK (id = 1),
	gen   INTEGER NOT NULL,
	n     INTEGER NOT NULL,
	graph BLOB NOT NULL
);

CREATE TRIGGER IF NOT EXISTS docs_ai AFTER INSERT ON docs BEGIN
	INSERT INTO docs_fts(rowid, title, headings, body)
	VALUES (new.id, new.title, new.headings, new.body);
END;
CREATE TRIGGER IF NOT EXISTS docs_ad AFTER DELETE ON docs BEGIN
	INSERT INTO docs_fts(docs_fts, rowid, title, headings, body)
	VALUES ('delete', old.id, old.title, old.headings, old.body);
	DELETE FROM chunks      WHERE doc_id = old.id;
	DELETE FROM embeddings  WHERE doc_id = old.id;
	DELETE FROM embed_queue WHERE doc_id = old.id;
	UPDATE meta SET value = CAST(value AS INTEGER) + 1 WHERE key = 'emb_gen';
END;
CREATE TRIGGER IF NOT EXISTS docs_au AFTER UPDATE OF title, headings, body ON docs BEGIN
	INSERT INTO docs_fts(docs_fts, rowid, title, headings, body)
	VALUES ('delete', old.id, old.title, old.headings, old.body);
	INSERT INTO docs_fts(rowid, title, headings, body)
	VALUES (new.id, new.title, new.headings, new.body);
END;
`

// initSchema brings the database to SchemaVersion: fresh files get v2
// directly, v1 files are migrated in one transaction. Idempotent and safe
// against concurrent openers (the transaction takes the write lock first and
// re-reads user_version inside it).
func initSchema(ctx context.Context, db *sql.DB, path string) error {
	var ver int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil {
		return err
	}
	if ver >= SchemaVersion {
		return nil
	}
	if err := backupV1(ctx, db, path); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil) // _txlock=immediate: write lock now
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil {
		return err
	}
	if ver >= SchemaVersion {
		return nil // another process migrated while we waited for the lock
	}
	if _, err := tx.ExecContext(ctx, schemaV2); err != nil {
		return fmt.Errorf("create v2 schema: %w", err)
	}
	if hasTable(ctx, tx, "pages") {
		if err := migrateV1(ctx, tx); err != nil {
			return fmt.Errorf("migrate v1: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// queryRower is the QueryRowContext surface shared by *sql.DB and *sql.Tx.
type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// backupV1 snapshots a v1 file to <path>.v1.bak before the destructive
// migration (which drops the v1 tables). VACUUM INTO refuses to run inside a
// transaction, so this happens first. An existing backup is kept — a re-run
// after a failed migration must not overwrite the pristine copy. The
// snapshot goes to a temp name and is renamed so a crash never leaves a
// truncated .bak that would pass the exists check.
func backupV1(ctx context.Context, db *sql.DB, path string) error {
	if !hasTable(ctx, db, "pages") {
		return nil // fresh file, nothing to lose
	}
	bak := path + ".v1.bak"
	if _, err := os.Stat(bak); err == nil {
		return nil
	}
	tmp := bak + ".tmp"
	_ = os.Remove(tmp) // VACUUM INTO needs a non-existent target
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return fmt.Errorf("backup v1 index: %w", err)
	}
	if err := os.Rename(tmp, bak); err != nil {
		return fmt.Errorf("backup v1 index: %w", err)
	}
	fmt.Fprintf(os.Stderr, "webx: migrating index to v2; v1 backup written to %s\n", bak)
	return nil
}

func hasTable(ctx context.Context, tx queryRower, name string) bool {
	var n int
	_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name = ?`, name).Scan(&n)
	return n > 0
}

// migrateV1 copies v1 rows into v2 inside tx: pages -> docs (the FTS index is
// populated by the insert trigger) and embeds -> chunks + embeddings, where
// the old float32 blobs are normalized and int8-quantized on the way. The v1
// tables are dropped afterwards. v1 content hashes did not exist, so hash is
// left empty and the first re-index of each URL rewrites it.
func migrateV1(ctx context.Context, tx *sql.Tx) error {
	// v1 deleted-then-inserted per URL, but be defensive about duplicates:
	// keep the newest row per url.
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO docs(url, title, headings, body, fetched_at)
		SELECT url, title, headings, body, CAST(fetched_at AS INTEGER)
		FROM pages
		WHERE rowid IN (SELECT max(rowid) FROM pages GROUP BY url)
		ORDER BY rowid`); err != nil {
		return err
	}
	if hasTable(ctx, tx, "embeds") {
		if err := migrateV1Embeds(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE embeds`); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `DROP TABLE pages`)
	return err
}

func migrateV1Embeds(ctx context.Context, tx *sql.Tx) error {
	// v1 had two shapes: (url PK, vec) and (url, seq, vec, text).
	var hasSeq bool
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(embeds)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		hasSeq = hasSeq || name == "seq"
	}
	rows.Close()
	if !hasSeq {
		return nil // page-level v1 vectors carry no chunk text: re-embed on next index
	}

	type old struct {
		url, text string
		seq       int
		vec       []byte
	}
	var olds []old
	rows, err = tx.QueryContext(ctx, `SELECT url, seq, vec, text FROM embeds WHERE vec IS NOT NULL`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var o old
		if err := rows.Scan(&o.url, &o.seq, &o.vec, &o.text); err != nil {
			rows.Close()
			return err
		}
		olds = append(olds, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	insChunk, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO chunks(doc_id, seq, text) VALUES (?,?,?)`)
	if err != nil {
		return err
	}
	defer insChunk.Close()
	insVec, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO embeddings(doc_id, seq, dim, scale, vec) VALUES (?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insVec.Close()
	for _, o := range olds {
		var id int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM docs WHERE url = ?`, o.url).Scan(&id); err != nil {
			continue // orphan vector: its page is gone
		}
		f := blobToF32(o.vec)
		if len(f) == 0 {
			continue
		}
		q := make([]int8, len(f))
		scale := quantizeInto(q, f)
		if _, err := insChunk.ExecContext(ctx, id, o.seq, o.text); err != nil {
			return err
		}
		if _, err := insVec.ExecContext(ctx, id, o.seq, len(f), float64(scale), i8ToBlob(q)); err != nil {
			return err
		}
	}
	if len(olds) > 0 {
		_, err = tx.ExecContext(ctx, `UPDATE meta SET value = CAST(value AS INTEGER) + 1 WHERE key = 'emb_gen'`)
	}
	return err
}

// blobToF32 decodes a v1 little-endian float32 blob.
func blobToF32(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(uint32(b[i*4]) | uint32(b[i*4+1])<<8 | uint32(b[i*4+2])<<16 | uint32(b[i*4+3])<<24)
	}
	return v
}

func i8ToBlob(q []int8) []byte {
	b := make([]byte, len(q))
	for i, x := range q {
		b[i] = byte(x)
	}
	return b
}
