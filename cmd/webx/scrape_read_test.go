package main

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/kasyap1234/webx/internal/testconf"
	"github.com/kasyap1234/webx/web/index"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kasyap1234/webx/web/fetch"
)

const cliPage = "# Acme\n\n## Rate limits\n\nThe rate limit is 100 requests per minute per key. Exceeding it returns HTTP 429.\n\n" +
	"## About\n\nAcme was founded in 2019 by two engineers who liked payments.\n"

func cliDoc() *fetch.Document {
	return &fetch.Document{URL: "https://a.example/", FinalURL: "https://a.example/", Title: "Acme", StatusCode: 200, Markdown: cliPage}
}

func noLLMEnv(t *testing.T) {
	t.Helper()
	testconf.Set(t, fetch.Configure, fetch.Settings{})
	testconf.Set(t, index.Configure, index.Settings{})
}

func TestRenderReadHighlightsText(t *testing.T) {
	noLLMEnv(t)
	var out, errb bytes.Buffer
	if err := renderRead(context.Background(), &out, &errb, cliDoc(), "rate limit per minute", "", 0, "text"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "[1] Acme > Rate limits") || !strings.Contains(out.String(), "100 requests per minute") {
		t.Fatalf("stdout = %q", out.String())
	}
	if strings.Contains(out.String(), "founded") {
		t.Fatal("unrelated section leaked into highlights")
	}
	if !strings.Contains(errb.String(), "saved") {
		t.Fatalf("token accounting must be reported: %q", errb.String())
	}
}

func TestRenderReadJSONAccounting(t *testing.T) {
	noLLMEnv(t)
	var out, errb bytes.Buffer
	if err := renderRead(context.Background(), &out, &errb, cliDoc(), "rate limit", "", 50, "json"); err != nil {
		t.Fatal(err)
	}
	var got struct {
		URL            string `json:"url"`
		Query          string `json:"query"`
		Highlights     []struct{ Text string }
		TokensFull     int `json:"tokens_full"`
		TokensReturned int `json:"tokens_returned"`
		TokensSaved    int `json:"tokens_saved"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if got.URL == "" || got.Query != "rate limit" || len(got.Highlights) == 0 ||
		got.TokensFull <= 0 || got.TokensReturned > 50 || got.TokensSaved != got.TokensFull-got.TokensReturned {
		t.Fatalf("got %+v", got)
	}
}

func TestRenderReadQuestionWithoutLLMIsNull(t *testing.T) {
	noLLMEnv(t)
	var out, errb bytes.Buffer
	if err := renderRead(context.Background(), &out, &errb, cliDoc(), "", "what is the rate limit?", 0, "json"); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if v, has := got["answer"]; !has || v != nil {
		t.Fatalf("answer must be explicit null: %v", got)
	}
	if hs, _ := got["highlights"].([]any); len(hs) == 0 || got["tokens_saved"] == nil {
		t.Fatalf("highlights/accounting missing: %v", got)
	}
	if !strings.Contains(errb.String(), "no LLM configured") {
		t.Fatalf("stderr = %q", errb.String())
	}
}

func TestRenderReadRejectsUnknownFormat(t *testing.T) {
	if err := renderRead(context.Background(), &bytes.Buffer{}, &bytes.Buffer{}, cliDoc(), "x", "", 0, "yaml"); err == nil {
		t.Fatal("want error for unknown format")
	}
}

// End to end through the real command: --query returns passages by default,
// --full restores the whole page.
func TestScrapeQueryFlagVsFull(t *testing.T) {
	noLLMEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/markdown")
		_, _ = w.Write([]byte(cliPage))
	}))
	defer srv.Close()
	t.Cleanup(func() { readQuery, readQuestion, readFull = "", "", false })

	code, out, errs := runCLI(t, "scrape", srv.URL, "--raw", "--query", "rate limit per minute")
	if code != 0 || !strings.Contains(out, "100 requests per minute") || strings.Contains(out, "founded") {
		t.Fatalf("--query: code=%d out=%q err=%q", code, out, errs)
	}
	code, out, errs = runCLI(t, "scrape", srv.URL, "--raw", "--query", "rate limit per minute", "--full")
	if code != 0 || !strings.Contains(out, "founded") {
		t.Fatalf("--full: code=%d out=%q err=%q", code, out, errs)
	}
}
