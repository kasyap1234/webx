package search

import (
	"os"
	"testing"
)

// TestMain points the on-disk caches at a throwaway directory so tests never
// read or pollute the developer's real ~/.webx.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "webx-search-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("WEBX_INDEX_DB", dir+"/index.db")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
