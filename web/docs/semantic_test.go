package docs

import (
	"context"
	"encoding/json"
	"github.com/kasyap1234/webx/internal/testconf"
	"github.com/kasyap1234/webx/web/index"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSemanticPackSearch builds a pack with a stub OpenAI-compatible embedder
// and proves the vector side contributes: "teardown" shares no words with
// the docs, so only cosine similarity can find the cleanup passage.
func TestSemanticPackSearch(t *testing.T) {
	embed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		var texts []string
		if json.Unmarshal(req.Input, &texts) != nil {
			var one string
			_ = json.Unmarshal(req.Input, &one)
			texts = []string{one}
		}
		data := make([]map[string]any, len(texts))
		for i, tx := range texts {
			v := []float32{0, 1, 0, 0}
			if low := strings.ToLower(tx); strings.Contains(low, "cleanup") || strings.Contains(low, "teardown") {
				v = []float32{1, 0, 0, 0}
			}
			data[i] = map[string]any{"embedding": v, "index": i}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(embed.Close)
	testconf.Set(t, index.Configure, index.Settings{EmbedModel: "stub", EmbedBase: embed.URL})

	store := Store{Dir: t.TempDir()}
	m := buildDemo(t, store, newDocsSite(t), "1.0.0")
	if !m.Embedded || m.EmbedModel != "stub" {
		t.Fatalf("manifest should record vectors: %+v", m)
	}
	res, err := store.Search(context.Background(), SearchOptions{Query: "teardown"})
	if err != nil || len(res) == 0 || !strings.HasSuffix(res[0].URL, "/docs/hooks") {
		t.Fatalf("semantic search = %+v, %v", res, err)
	}
}
