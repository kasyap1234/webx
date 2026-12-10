package serve

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/kasyap1234/webx/web/index"
)

// countingSet is an indexSet capped at max whose opens are counted.
func countingSet(t *testing.T, max int) (*indexSet, *atomic.Int32) {
	t.Helper()
	var opens atomic.Int32
	is := newIndexSet()
	is.max = max
	is.open = func(path string) (*index.Index, error) {
		opens.Add(1)
		return index.Open(filepath.Join(t.TempDir(), "idx.db"))
	}
	t.Cleanup(is.Close)
	return is, &opens
}

func TestIndexSetEvictsIdleBeyondCap(t *testing.T) {
	is, opens := countingSet(t, 2)
	for _, owner := range []string{"aa", "bb", "cc"} {
		_, done := is.For(owner)
		done()
	}
	if n := len(is.entries); n != 2 {
		t.Fatalf("%d handles kept, cap is 2", n)
	}
	if _, ok := is.entries[mustPath(t, "aa")]; ok {
		t.Fatal("least recently used handle survived")
	}
	_, done := is.For("aa") // evicted → reopened
	done()
	if opens.Load() != 4 {
		t.Fatalf("opens = %d, want 4 (reopen after eviction)", opens.Load())
	}
}

func TestIndexSetNeverClosesInUseHandle(t *testing.T) {
	is, _ := countingSet(t, 1)
	held, release := is.For("aa")
	for _, owner := range []string{"bb", "cc"} {
		_, done := is.For(owner)
		done()
	}
	if _, ok := is.entries[mustPath(t, "aa")]; !ok {
		t.Fatal("leased handle was evicted")
	}
	// Still usable: a closed *index.Index would error here.
	if _, err := held.Get(t.Context(), "https://example.com/"); err != nil && err.Error() == "sql: database is closed" {
		t.Fatalf("leased handle was closed: %v", err)
	}
	release()
	release() // idempotent
	if n := len(is.entries); n > 1 {
		t.Fatalf("%d handles after release, cap is 1", n)
	}
}

func TestIndexSetRejectsUnsafeOwner(t *testing.T) {
	is, _ := countingSet(t, 2)
	if idx, done := is.For("../etc"); idx != nil {
		done()
		t.Fatal("path-traversal owner got an index")
	}
}

func mustPath(t *testing.T, owner string) string {
	t.Helper()
	p, ok := indexPath(owner)
	if !ok {
		t.Fatalf("no path for %q", owner)
	}
	return p
}
