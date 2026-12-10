package index

import "sync/atomic"

// Settings are the operator-level knobs of the index package. The package
// never reads the environment: the host program calls Configure once at
// startup. The zero value is valid (default path, lexical-only search,
// chunk-level embeddings).
type Settings struct {
	DB         string // index file; "" → ~/.webx/index.db
	EmbedModel string // "" disables semantic search
	EmbedBase  string // OpenAI-compatible base; "" → http://localhost:11434/v1
	EmbedKey   string // optional bearer
	PageEmbed  bool   // one vector per page instead of per chunk
	ANNMin     int    // vector count from which the ANN graph is built; <= 0 → 250k
}

var settings atomic.Pointer[Settings]

// Configure installs s process-wide and returns the previous settings so
// tests can restore them. Indexes opened earlier keep the embedder they were
// opened with.
func Configure(s Settings) (prev Settings) {
	prev = current()
	settings.Store(&s)
	return prev
}

func current() Settings {
	if s := settings.Load(); s != nil {
		return *s
	}
	return Settings{}
}

// EmbedModel returns the configured embedding model ("" = semantic search off).
func EmbedModel() string { return current().EmbedModel }
