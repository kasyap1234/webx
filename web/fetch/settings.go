package fetch

import (
	"strings"
	"sync/atomic"
	"time"
)

// Settings are the operator-level knobs of the fetch package. The package
// never reads the environment: the host program calls Configure once at
// startup (the zero value is a valid, fully-defaulted configuration).
type Settings struct {
	Proxy            string   // default outbound proxy; always trusted
	ProxyAllow       []string // lower-case host / host:port proxies callers may request
	BotKey           string   // Web Bot Auth: Ed25519 JWK file
	BotDirectory     string   // Web Bot Auth: key directory URL
	CrawlConcurrency int      // default crawl parallelism; <= 0 → 4
	LLM              LLMSettings
}

// LLMSettings configures the OpenAI-compatible chat backend. Zero fields take
// the defaults noted below.
type LLMSettings struct {
	Base      string        // default http://localhost:11434/v1
	Model     string        // default llama3.1
	Key       string        // optional bearer
	MaxTokens int           // default 4096
	Timeout   time.Duration // default 120s
}

const (
	defaultLLMBase      = "http://localhost:11434/v1"
	defaultLLMModel     = "llama3.1"
	defaultLLMMaxTokens = 4096
	defaultLLMTimeout   = 120 * time.Second
	defaultCrawlConc    = 4
)

var settings atomic.Pointer[Settings]

// Configure installs s process-wide and returns the previous settings, so
// tests can restore them. Safe for concurrent use with running fetches.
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

func llmBase() string {
	if b := current().LLM.Base; b != "" {
		return strings.TrimRight(b, "/")
	}
	return defaultLLMBase
}

func llmModel() string {
	if m := current().LLM.Model; m != "" {
		return m
	}
	return defaultLLMModel
}

func llmMaxTokens() int {
	if n := current().LLM.MaxTokens; n > 0 {
		return n
	}
	return defaultLLMMaxTokens
}

func llmTimeout() time.Duration {
	if d := current().LLM.Timeout; d > 0 {
		return d
	}
	return defaultLLMTimeout
}

// LLMConfigured reports whether the operator pointed webx at a chat model.
// The Ollama default alone does not count: asking an endpoint nobody set up
// would turn every question into a connection error.
func LLMConfigured() bool {
	l := current().LLM
	return l.Base != "" || l.Model != "" || l.Key != ""
}
