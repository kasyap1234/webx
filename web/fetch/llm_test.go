package fetch

import (
	"context"
	"encoding/json"
	"github.com/kasyap1234/webx/internal/testconf"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStructuredUnsupported(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"openai style", `{"error":{"message":"'response_format.type' must be 'json_schema'"}}`, true},
		{"openrouter wrapped", `{"error":{"message":"Provider returned error","metadata":{"raw":"does not support feature: structured-outputs"}}}`, true},
		{"unrelated 400", `{"error":{"message":"model not found"}}`, false},
		{"empty", ``, false},
	}
	for _, c := range cases {
		if got := structuredUnsupported([]byte(c.body)); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestLLMMaxTokens(t *testing.T) {
	if got := llmMaxTokens(); got != 4096 {
		t.Fatalf("default: got %d want 4096", got)
	}
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.MaxTokens = 512 })
	if got := llmMaxTokens(); got != 512 {
		t.Fatalf("override: got %d want 512", got)
	}
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.MaxTokens = -5 })
	if got := llmMaxTokens(); got != 4096 {
		t.Fatalf("non-positive falls back: got %d want 4096", got)
	}
}

func TestLLMTimeout(t *testing.T) {
	if got := llmTimeout(); got != 120*time.Second {
		t.Fatalf("default: got %s want 120s", got)
	}
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.Timeout = 600 * time.Second })
	if got := llmTimeout(); got != 600*time.Second {
		t.Fatalf("override: got %s want 600s", got)
	}
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.Timeout = 0 })
	if got := llmTimeout(); got != 120*time.Second {
		t.Fatalf("zero falls back: got %s want 120s", got)
	}
}

func TestLLMHealthModelReady(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": "test-model"}},
		})
	}))
	defer srv.Close()
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.Base, s.LLM.Model = srv.URL, "test-model" })
	ok, _, note := LLMHealth(context.Background())
	if !ok || note != "model ready" {
		t.Fatalf("got ok=%v note=%q want model ready", ok, note)
	}
}

func TestLLMHealthModelMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": "other-model"}},
		})
	}))
	defer srv.Close()
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.Base, s.LLM.Model = srv.URL, "test-model" })
	ok, _, note := LLMHealth(context.Background())
	if ok || !strings.Contains(note, "not listed") {
		t.Fatalf("got ok=%v note=%q want model-not-listed", ok, note)
	}
}

func TestLLMHealthUnreachable(t *testing.T) {
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.Base = "http://127.0.0.1:1" })
	ok, _, note := LLMHealth(context.Background())
	if ok || !strings.Contains(note, "unreachable") {
		t.Fatalf("got ok=%v note=%q want unreachable", ok, note)
	}
}

func TestLLMChatRetries429ThenSucceeds(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": "ok"}},
			},
		})
	}))
	defer srv.Close()
	testconf.Update(t, Configure, func(s *Settings) { s.LLM.Base = srv.URL })
	out, err := LLMChat(context.Background(), "sys", "user", false)
	if err != nil || out != "ok" {
		t.Fatalf("got out=%q err=%v", out, err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 attempts, got %d", calls)
	}
}
