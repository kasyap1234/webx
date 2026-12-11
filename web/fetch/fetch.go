package fetch

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/kasyap1234/webx/web/render"
)

// Fetch retrieves a URL and returns clean markdown plus metadata. It is a
// staged pipeline — each stage a small function, see download.go and
// pipeline.go:
//
//	prepare → download → classify/decode → extract → postProcess → enrich
func Fetch(ctx context.Context, freq FetchRequest) (*Document, error) {
	f := newFetcher(freq)

	// Transcript is a YouTube-only shortcut — captions come from the
	// InnerTube API, not the watch page, so the whole pipeline is skipped.
	// A non-YouTube URL is an honest error, not a fallback.
	if f.freq.Transcript {
		return f.transcript(ctx)
	}
	// Session-only request: act on an already-open named tab, no HTTP fetch.
	if f.fetchURL == "" && f.freq.PageSession != "" && f.freq.Render {
		return f.sessionRender(ctx)
	}

	if err := f.prepare(ctx); err != nil {
		return nil, err
	}
	pg, err := f.download(ctx)
	if err != nil {
		return nil, err
	}
	if pg.status != http.StatusOK {
		return f.nonOK(ctx, pg)
	}
	return f.process(ctx, pg)
}

// transcript serves the YouTube captions fast path.
func (f *fetcher) transcript(ctx context.Context) (*Document, error) {
	vid := YouTubeID(f.fetchURL)
	if vid == "" {
		return nil, fmt.Errorf("transcript: %s is not a YouTube video URL", f.freq.URL)
	}
	if err := f.prepare(ctx); err != nil {
		return nil, err
	}
	tr, err := YouTubeTranscript(ctx, vid, f.freq.TranscriptLang, f.client)
	if err != nil {
		return nil, err
	}
	doc := &Document{
		URL: f.freq.URL, FinalURL: f.fetchURL, StatusCode: 200,
		Title: tr.Title, Markdown: tr.Text, TextLength: len(tr.Text),
		Transcript: tr, TierUsed: "transcript",
		DurationMs: time.Since(f.started).Milliseconds(),
	}
	if f.freq.RedactPII {
		doc.Redact()
	}
	return doc, nil
}

// sessionRender drives an already-open named tab without fetching.
func (f *fetcher) sessionRender(ctx context.Context) (*Document, error) {
	if err := f.preflight(ctx); err != nil {
		return nil, err
	}
	rdoc, err := render.Render(ctx, req2render(f.freq, nil))
	if err != nil {
		return nil, fmt.Errorf("page session %q: %w", f.freq.PageSession, err)
	}
	doc := docFromRendered(&Document{URL: f.freq.URL}, rdoc, f.freq, nil)
	if f.freq.RedactPII {
		doc.Redact()
	}
	return doc, nil
}

// ignoredRenderOpts lists the render-path options the caller set that
// never ran because no browser was involved — silent ignores are the
// worst kind of wrong answer for an agent.
func ignoredRenderOpts(freq FetchRequest) []string {
	var ig []string
	flags := []struct {
		name string
		set  bool
	}{
		{"wait_for", freq.WaitFor != ""},
		{"actions", freq.Actions != ""},
		{"scrolls", freq.Scrolls > 0},
		{"screenshot", freq.Screenshot},
		{"stealth", freq.Stealth},
		{"profile", freq.Profile != ""},
		{"block_ads", freq.BlockTrackers},
		{"text_mode", freq.BlockMedia},
		{"mobile", freq.Mobile},
		{"locale", freq.Locale != ""},
		{"timezone", freq.Timezone != ""},
		{"capture_network", freq.NetworkCapture},
		{"capture_console", freq.ConsoleCapture},
		{"pdf", freq.WantPDF},
		{"mhtml", freq.WantMHTML},
		{"page_session", freq.PageSession != ""},
		{"pierce_dom", freq.PierceDOM},
		{"scroll_selector", freq.ScrollSelector != ""},
		{"a11y", freq.WantA11y},
		{"engine", freq.RenderEngine != ""},
	}
	for _, f := range flags {
		if f.set {
			ig = append(ig, f.name)
		}
	}
	return ig
}
