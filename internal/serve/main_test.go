package serve

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/kasyap1234/webx/internal/store"
	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/search"
)

var errOffline = errors.New("serve tests are hermetic: stub fetchFn/searchFn/crawlFn")

// TestMain makes the package hermetic: every outbound entry fails fast until
// a test stubs it, so no test can reach the real network (or hang on it).
func TestMain(m *testing.M) {
	fetchFn = func(context.Context, fetch.FetchRequest) (*fetch.Document, error) { return nil, errOffline }
	crawlFn = func(context.Context, fetch.CrawlRequest, func(string, ...any)) (*fetch.CrawlResult, error) {
		return nil, errOffline
	}
	searchFn = func(context.Context, search.Request) *search.Response {
		return &search.Response{Errors: map[string]string{"offline": errOffline.Error()}}
	}
	// Per-tenant indexes, cookie jars and the like live under $HOME/.webx.
	home, err := os.MkdirTemp("", "webx-serve-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// newServer builds a Server whose background work is drained at test end.
// Register the store's cleanup first (mustStore does): cleanups run LIFO, so
// the ledger flushes before the store closes.
func newServer(t *testing.T, st store.Store) *Server {
	t.Helper()
	return newServerWith(t, st, Options{})
}

// newServerWith is newServer with explicit options.
func newServerWith(t *testing.T, st store.Store, o Options) *Server {
	t.Helper()
	s := New(st, o)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return s
}
