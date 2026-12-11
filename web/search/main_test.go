package search

import (
	"os"
	"testing"

	"github.com/kasyap1234/webx/web/index"
)

// TestMain points the on-disk caches at a throwaway directory so tests never
// read or pollute the developer's real ~/.webx.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "webx-search-test")
	if err != nil {
		panic(err)
	}
	index.Configure(index.Settings{DB: dir + "/index.db"})
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
