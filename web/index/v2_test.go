package index

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"github.com/kasyap1234/webx/internal/testconf"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// ─── schema / migration ─────────────────────────────────────────────────────

const v1Schema = `
CREATE VIRTUAL TABLE pages USING fts5(
	url UNINDEXED, title, headings, body, fetched_at UNINDEXED,
	tokenize = 'porter unicode61', prefix = '2 3');
CREATE TABLE embeds(url TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0, vec BLOB, text TEXT NOT NULL DEFAULT '', PRIMARY KEY(url, seq));
CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '');`

func f32Blob(v ...float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(f))
	}
	return b
}

func seedV1(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		v1Schema,
		`INSERT INTO pages(url,title,headings,body,fetched_at) VALUES ('https://a.test/1','Alpha','Intro','the quick brown fox', strftime('%s','now'))`,
		`INSERT INTO pages(url,title,headings,body,fetched_at) VALUES ('https://a.test/2','Beta','','a lazy dog sleeps', '1700000000')`,
		// stale duplicate of /1 (v1 could in theory hold one): newest rowid must win
		`INSERT INTO pages(url,title,headings,body,fetched_at) VALUES ('https://a.test/1','Alpha v2','Intro','the quick brown fox jumps', strftime('%s','now'))`,
		`INSERT INTO meta VALUES ('embed_model','test-embed')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO embeds VALUES ('https://a.test/1', 1, ?, 'the quick brown fox')`, f32Blob(3, 4, 0, 0)); err != nil {
		t.Fatal(err)
	}
	// orphan vector (page gone) must be dropped, not crash the migration
	if _, err := db.Exec(`INSERT INTO embeds VALUES ('https://gone.test/', 1, ?, 'x')`, f32Blob(1, 0, 0, 0)); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateFromV1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	seedV1(t, path)
	ctx := context.Background()

	idx, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	var ver int
	idx.db.QueryRow(`PRAGMA user_version`).Scan(&ver)
	if ver != SchemaVersion {
		t.Fatalf("user_version = %d", ver)
	}
	if n := count(t, idx, `SELECT count(*) FROM sqlite_master WHERE name IN ('pages','embeds')`); n != 0 {
		t.Fatalf("v1 tables survived migration: %d", n)
	}
	if n, _ := idx.Stats(ctx); n != 2 {
		t.Fatalf("docs = %d, want 2 (duplicate url collapsed)", n)
	}
	p, err := idx.Get(ctx, "https://a.test/1")
	if err != nil || p.Title != "Alpha v2" {
		t.Fatalf("newest duplicate must win: %+v %v", p, err)
	}
	// FTS populated by the insert trigger; headings column carried over.
	if hits, err := idx.Query(ctx, "fox", 5); err != nil || len(hits) != 1 {
		t.Fatalf("fts after migrate: %v %v", hits, err)
	}
	if hits, _ := idx.Query(ctx, "Intro", 5); len(hits) != 1 {
		t.Fatal("headings not migrated")
	}
	// Vectors: normalized + quantized; orphan dropped.
	if n := count(t, idx, `SELECT count(*) FROM embeddings`); n != 1 {
		t.Fatalf("embeddings = %d, want 1", n)
	}
	vs, err := idx.vectors(ctx)
	if err != nil || vs.n != 1 {
		t.Fatalf("vectors: %v %v", vs, err)
	}
	q := normalized([]float32{3, 4, 0, 0}) // (0.6, 0.8, 0, 0)
	if got := vs.scales[0] * dotF32I8(q, vs.vec(0)); got < 0.99 {
		t.Fatalf("migrated vector cosine with itself = %v", got)
	}
	if n := count(t, idx, `SELECT count(*) FROM chunks WHERE text = 'the quick brown fox'`); n != 1 {
		t.Fatal("chunk text not migrated")
	}
	// Idempotent: reopening a v2 file does nothing destructive.
	idx.Close()
	idx2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer idx2.Close()
	if n, _ := idx2.Stats(ctx); n != 2 {
		t.Fatalf("reopen changed docs: %d", n)
	}
}

func TestFreshFileIsV2(t *testing.T) {
	idx := openTemp(t)
	var ver int
	idx.db.QueryRow(`PRAGMA user_version`).Scan(&ver)
	if ver != 2 {
		t.Fatalf("user_version = %d", ver)
	}
	var mode, sync string
	idx.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	idx.db.QueryRow(`PRAGMA synchronous`).Scan(&sync)
	if mode != "wal" || sync != "1" { // 1 = NORMAL
		t.Fatalf("pragmas: journal=%s synchronous=%s", mode, sync)
	}
	var temp int
	idx.db.QueryRow(`PRAGMA temp_store`).Scan(&temp)
	if temp != 2 { // MEMORY
		t.Fatalf("temp_store = %d", temp)
	}
}

// Every URL lookup must be an index seek on the UNIQUE url index, never a scan.
func TestURLLookupsUseUniqueIndex(t *testing.T) {
	idx := openTemp(t)
	for _, q := range []string{
		`SELECT id, hash FROM docs WHERE url = 'x'`,
		`SELECT url, title, body, fetched_at FROM docs WHERE url = 'x'`,
		`SELECT fetched_at FROM docs WHERE url = 'x'`,
	} {
		rows, err := idx.db.Query(`EXPLAIN QUERY PLAN ` + q)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			rows.Scan(&id, &parent, &notused, &detail)
			plan.WriteString(detail + ";")
		}
		rows.Close()
		if !strings.Contains(plan.String(), "USING") || strings.Contains(plan.String(), "SCAN") {
			t.Fatalf("%q plan = %s", q, plan.String())
		}
	}
}

// ─── writer / FTS sync ──────────────────────────────────────────────────────

func TestUpsertKeepsOneRowAndSyncsFTS(t *testing.T) {
	ctx := context.Background()
	idx := openTemp(t)
	put := func(title, body string) {
		t.Helper()
		if err := idx.Put(ctx, Page{URL: "https://x.test/p", Title: title, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	put("Old", "zebra stripes")
	put("New", "giraffe necks")
	if n, _ := idx.Stats(ctx); n != 1 {
		t.Fatalf("docs = %d", n)
	}
	if hits, _ := idx.Query(ctx, "zebra", 5); len(hits) != 0 {
		t.Fatalf("stale FTS entry survived update: %v", hits)
	}
	if hits, _ := idx.Query(ctx, "giraffe", 5); len(hits) != 1 || hits[0].Title != "New" {
		t.Fatalf("updated content not searchable: %v", hits)
	}
	if _, err := idx.DeleteOlderThan(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if hits, _ := idx.Query(ctx, "giraffe", 5); len(hits) != 0 {
		t.Fatalf("deleted doc still in FTS: %v", hits)
	}
	// FTS integrity check (external-content tables corrupt if triggers drift).
	if _, err := idx.db.Exec(`INSERT INTO docs_fts(docs_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("fts integrity: %v", err)
	}
}

func TestUnchangedContentOnlyRefreshesTimestamp(t *testing.T) {
	ctx := context.Background()
	idx := openTemp(t)
	p := Page{URL: "https://x.test/p", Title: "T", Body: "same body", FetchedAt: time.Unix(1000, 0), ETag: "e1"}
	idx.Put(ctx, p)
	var id1 int64
	idx.db.QueryRow(`SELECT id FROM docs`).Scan(&id1)
	p.FetchedAt, p.ETag = time.Unix(2000, 0), "e2"
	idx.Put(ctx, p)
	var id2, ts int64
	var etag string
	idx.db.QueryRow(`SELECT id, fetched_at, etag FROM docs`).Scan(&id2, &ts, &etag)
	if id1 != id2 || ts != 2000 || etag != "e2" {
		t.Fatalf("id %d->%d fetched_at=%d etag=%s", id1, id2, ts, etag)
	}
}

func TestConcurrentPutsGroupCommit(t *testing.T) {
	ctx := context.Background()
	idx := openTemp(t)
	const n = 400
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if err := idx.Put(ctx, Page{URL: fmt.Sprintf("https://x.test/%d", i%250), Title: "T", Body: fmt.Sprintf("body %d searchterm", i)}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got, _ := idx.Stats(ctx); got != 250 {
		t.Fatalf("docs = %d, want 250 unique urls", got)
	}
	if hits, _ := idx.Query(ctx, "searchterm", 300); len(hits) != 250 {
		t.Fatalf("fts rows = %d", len(hits))
	}
}

func TestPutAfterCloseAndEmptyURL(t *testing.T) {
	idx, err := Open(filepath.Join(t.TempDir(), "i.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Put(context.Background(), Page{}); err == nil {
		t.Fatal("empty url must error")
	}
	idx.Close()
	if err := idx.Put(context.Background(), Page{URL: "https://x.test/", Body: "b"}); err != ErrClosed {
		t.Fatalf("Put after Close = %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("double close: %v", err)
	}
}

func TestDeleteCascadesToVectors(t *testing.T) {
	useEmbedStub(t, newEmbedStub(t))
	ctx := context.Background()
	idx := openTemp(t)
	idx.Put(ctx, Page{URL: "https://x.test/a", Title: "A", Body: guideBody})
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if count(t, idx, `SELECT count(*) FROM embeddings`) == 0 {
		t.Fatal("no vectors")
	}
	if _, err := idx.DeleteOlderThan(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"embeddings", "chunks", "embed_queue"} {
		if n := count(t, idx, `SELECT count(*) FROM `+tbl); n != 0 {
			t.Fatalf("%s kept %d rows after doc delete", tbl, n)
		}
	}
	// The vector snapshot must notice the deletion.
	if vs, _ := idx.vectors(ctx); vs.n != 0 {
		t.Fatalf("stale snapshot with %d vectors", vs.n)
	}
}

func TestListHostRangeScan(t *testing.T) {
	ctx := context.Background()
	idx := openTemp(t)
	for _, u := range []string{"https://docs.acme.io/b", "http://docs.acme.io/a", "https://docs.acme.io.evil/x", "https://other.io/x", "https://docs.acme.i/zz"} {
		idx.Put(ctx, Page{URL: u, Title: "t", Body: "b"})
	}
	pages, err := idx.ListHost(ctx, "docs.acme.io", 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range pages {
		got = append(got, p.URL)
	}
	want := "http://docs.acme.io/a https://docs.acme.io.evil/x https://docs.acme.io/b"
	// Prefix semantics are unchanged from v1 (starts-with host).
	if strings.Join(got, " ") != want {
		t.Fatalf("ListHost = %v", got)
	}
}

// ─── UTF-8 ──────────────────────────────────────────────────────────────────

func TestTruncateUTF8(t *testing.T) {
	s := "aé日😀z"
	for n := -1; n <= len(s)+2; n++ {
		got := TruncateUTF8(s, n)
		if !utf8.ValidString(got) {
			t.Fatalf("TruncateUTF8(%d) = %q invalid", n, got)
		}
		if len(got) > max(n, 0) || !strings.HasPrefix(s, got) {
			t.Fatalf("TruncateUTF8(%d) = %q", n, got)
		}
	}
	if TruncateEllipsis("日本語日本語", 7) != "日本…" {
		t.Fatalf("ellipsis = %q", TruncateEllipsis("日本語日本語", 7))
	}
	if TruncateEllipsis("short", 100) != "short" {
		t.Fatal("no-op truncation changed the string")
	}
}

func TestEmbedInputsAreRuneSafe(t *testing.T) {
	body := "# H\n\n" + strings.Repeat("日本語😀", 900) // far beyond the per-chunk caps
	for _, mode := range []string{"chunk", "page"} {
		testconf.Update(t, Configure, func(s *Settings) { s.PageEmbed = mode == "page" })
		for _, sp := range chunkSpecs("タイトル", body) {
			if !utf8.ValidString(sp.embedText) || !utf8.ValidString(sp.excerpt) {
				t.Fatalf("%s mode produced invalid UTF-8", mode)
			}
		}
	}
}

// ─── benchmarks ─────────────────────────────────────────────────────────────

func BenchmarkPutConcurrent(b *testing.B) {
	idx, err := Open(filepath.Join(b.TempDir(), "b.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer idx.Close()
	ctx := context.Background()
	body := strings.Repeat("lorem ipsum dolor sit amet consectetur ", 200)
	var seq int64
	var mu sync.Mutex
	b.ReportAllocs()
	b.SetParallelism(8)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			mu.Lock()
			seq++
			n := seq
			mu.Unlock()
			if err := idx.Put(ctx, Page{URL: fmt.Sprintf("https://b.test/%d", n), Title: "t", Body: body}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkQueryFTS(b *testing.B) {
	idx, err := Open(filepath.Join(b.TempDir(), "b.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer idx.Close()
	ctx := context.Background()
	for i := range 5000 {
		idx.Put(ctx, Page{URL: fmt.Sprintf("https://b.test/%d", i), Title: fmt.Sprintf("doc %d", i), Body: fmt.Sprintf("body about topic%d and goroutines", i%50)})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := idx.Query(ctx, "topic7 goroutines", 10); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGetByURL(b *testing.B) {
	idx, err := Open(filepath.Join(b.TempDir(), "b.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer idx.Close()
	ctx := context.Background()
	for i := range 20000 {
		idx.Put(ctx, Page{URL: fmt.Sprintf("https://b.test/%d", i), Title: "t", Body: "b"})
	}
	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		i++
		if _, err := idx.Get(ctx, fmt.Sprintf("https://b.test/%d", i%20000)); err != nil {
			b.Fatal(err)
		}
	}
}
