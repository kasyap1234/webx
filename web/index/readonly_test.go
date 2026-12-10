package index

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mustOpen(t *testing.T, path string) *Index {
	t.Helper()
	idx, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	return idx
}

// Close must never flush or write: a read-only consumer (search over a docs
// pack) with an embed model configured must leave the file byte-identical.
func TestCloseNeverMutatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idx.db")
	idx, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Put(context.Background(), Page{URL: "https://ex.com/a", Title: "A", Body: guideBody}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Embed endpoint configured but down.
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	useEmbedStub(t, &embedStub{srv: dead})

	for _, opt := range []OpenOptions{{}, {ReadOnly: true}} {
		r, err := OpenWith(path, opt)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := r.Query(context.Background(), "widgets", 5); err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("query+close took %v with the embed endpoint down", d)
		}
		after, _ := os.ReadFile(path)
		if !bytes.Equal(before, after) {
			t.Fatalf("file changed after read-only use (opts %+v)", opt)
		}
	}
}

// Close cancels an in-flight embedding request instead of waiting on it.
func TestCloseDoesNotBlockOnInflightEmbed(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	useEmbedStub(t, &embedStub{srv: srv})

	idx, err := Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Put(context.Background(), Page{URL: "https://ex.com/a", Title: "A", Body: guideBody}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("embed worker never issued a request")
	}
	start := time.Now()
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close blocked %v on an in-flight embed round", d)
	}
}

func TestFlushAndCloseEmbeds(t *testing.T) {
	useEmbedStub(t, newEmbedStub(t))
	path := filepath.Join(t.TempDir(), "idx.db")
	idx, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Put(context.Background(), Page{URL: "https://ex.com/a", Title: "A", Body: guideBody}); err != nil {
		t.Fatal(err)
	}
	if err := idx.FlushAndClose(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := mustOpen(t, path)
	if count(t, r, `SELECT count(*) FROM embeddings`) == 0 || count(t, r, `SELECT count(*) FROM embed_queue`) != 0 {
		t.Fatal("FlushAndClose left documents unembedded")
	}
}

func TestReadOnlyOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idx.db")
	if _, err := OpenWith(path, OpenOptions{ReadOnly: true}); err == nil {
		t.Fatal("read-only open of a missing file must fail")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("read-only open created the file")
	}
	w := mustOpen(t, path)
	if err := w.Put(context.Background(), Page{URL: "https://ex.com/a", Title: "A", Body: "hello"}); err != nil {
		t.Fatal(err)
	}
	r, err := OpenWith(path, OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Put(context.Background(), Page{URL: "https://ex.com/b", Body: "x"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Put on read-only index = %v, want ErrReadOnly", err)
	}
	if _, err := r.db.Exec(`DELETE FROM docs`); err == nil {
		t.Fatal("raw write succeeded on a read-only index")
	}
	if p, err := r.Get(context.Background(), "https://ex.com/a"); err != nil || p.Title != "A" {
		t.Fatalf("read-only Get = %+v, %v", p, err)
	}
}

// A content change must drop the old passages and vectors immediately and
// re-embed the new text.
func TestContentChangeDropsStaleChunks(t *testing.T) {
	useEmbedStub(t, newEmbedStub(t))
	ctx := context.Background()
	idx := openTemp(t)
	const url = "https://ex.com/g"
	if err := idx.Put(ctx, Page{URL: url, Title: "G", Body: guideBody}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if count(t, idx, `SELECT count(*) FROM embeddings`) == 0 {
		t.Fatal("setup: no vectors")
	}
	// Hold the round lock so the worker cannot re-embed before we look.
	idx.eq.mu.Lock()
	err := idx.Put(ctx, Page{URL: url, Title: "G", Body: "# New\n\nCompletely different text."})
	staleChunks := count(t, idx, `SELECT count(*) FROM chunks`)
	staleVecs := count(t, idx, `SELECT count(*) FROM embeddings`)
	queued := count(t, idx, `SELECT count(*) FROM embed_queue`)
	idx.eq.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if staleChunks != 0 || staleVecs != 0 || queued != 1 {
		t.Fatalf("after content change: chunks=%d vectors=%d queued=%d", staleChunks, staleVecs, queued)
	}
	if err := idx.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := count(t, idx, `SELECT count(*) FROM chunks WHERE text LIKE '%different%'`); got == 0 {
		t.Fatal("new content was not re-embedded")
	}
}

// A failing commit is reported to the caller (so the worker can back off)
// instead of being counted as an ordinary failure round.
func TestEmbedRoundReportsCommitError(t *testing.T) {
	useEmbedStub(t, newEmbedStub(t))
	ctx := context.Background()
	idx := openTemp(t)
	idx.eq.mu.Lock() // keep the worker out while the schema is broken
	err := idx.Put(ctx, Page{URL: "https://ex.com/g", Title: "G", Body: guideBody})
	if err == nil {
		_, err = idx.db.Exec(`DROP TABLE embeddings`)
	}
	idx.eq.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := idx.embedRound(ctx, true); err == nil {
		t.Fatal("embedRound hid a commit failure")
	}
	if err := idx.Flush(ctx); err == nil {
		t.Fatal("Flush must fail, and return, when commits keep failing")
	}
}
