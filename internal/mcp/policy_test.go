package mcp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kasyap1234/webx/web/netguard"
)

// Regression: with Options.Policy set (the /mcp HTTP endpoint), the default
// engines must refuse loopback/private targets instead of fetching them.
func TestPolicyBlocksPrivateFetch(t *testing.T) {
	hit := false
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		_, _ = w.Write([]byte("<html><body>secret</body></html>"))
	}))
	defer origin.Close()

	s := New(Options{
		Tools:  "all",
		Warn:   io.Discard,
		Policy: &netguard.Policy{BlockPrivate: true},
	})
	m := callTool(t, s, v20250618, "webx_read", `{"url":"`+origin.URL+`"}`)
	if m["isError"] != true {
		t.Errorf("private target should be refused: %v", m)
	}
	if hit {
		t.Error("origin was contacted despite the policy")
	}
}
