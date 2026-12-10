package fetch

// pipeline.go — stages 2–5 of the fetch pipeline, each a small function:
//
//	download (download.go) → classify/decode → extract → postProcess → enrich
//
// A stage reads the previous stage's output and never reaches back: the
// downloaded bytes are decoded once, parsed once (dom.go), and everything
// derived from the page reads that single parse.

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/kasyap1234/webx/web/netguard"
)

type contentKind int

const (
	kindHTML contentKind = iota
	kindMarkdown
	kindText
	kindPDF
	kindRawCode
)

// process runs a successful (200) download through the remaining stages.
func (f *fetcher) process(ctx context.Context, pg *fetched) (*Document, error) {
	kind, ct, note, err := f.classify(pg)
	if err != nil {
		return nil, err
	}
	if kind == kindPDF {
		return f.pdfDocument(pg)
	}
	decoded, err := decodeCharset(pg.body, ct)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: decode charset: %w", f.freq.URL, err)
	}
	doc := &Document{URL: f.freq.URL, FinalURL: pg.finalURL.String(), StatusCode: pg.status, TierUsed: f.httpTier()}
	if note != "" {
		doc.Warnings = append(doc.Warnings, note)
	}
	// llms.txt rides alongside extraction and is collected at the end.
	llms := startLLMSProbe(ctx, noRedirects(f.probe), pg.finalURL)

	if kind == kindRawCode {
		f.rawCodeDocument(doc, pg.finalURL, decoded)
		doc.LLMSTxt = llms()
		doc.DurationMs = time.Since(f.started).Milliseconds()
		return doc, nil
	}
	if doc, err = f.extract(ctx, doc, kind, decoded, pg.finalURL); err != nil {
		return nil, err
	}
	f.finish(ctx, doc, pg, decoded, llms)
	return doc, nil
}

// classify decides how to treat the body. Misconfigured origins ship HTML
// as octet-stream or with no type — a real failure mode — so generic types
// are body-sniffed; only genuinely unextractable bodies give up. It returns
// the effective content type and a warning when sniffing overrode it.
func (f *fetcher) classify(pg *fetched) (kind contentKind, ct, note string, err error) {
	ct = pg.contentType
	if isGenericType(ct) && !f.rawCode {
		sniffed := sniffContentType(pg.body)
		if sniffed == "" {
			return 0, "", "", &FetchError{Code: CodeUnsupportedType,
				Message: fmt.Sprintf("fetch %s: unsupported content type %q", f.freq.URL, ct)}
		}
		note = fmt.Sprintf("origin served %q — body sniffed as %s", ct, sniffed)
		ct = sniffed
	}
	switch {
	case isPDF(ct, pg.finalURL.String()):
		kind = kindPDF
	case f.rawCode:
		kind = kindRawCode
	case isMarkdown(ct):
		kind = kindMarkdown
	case isTextPlain(ct):
		kind = kindText
	}
	return kind, ct, note, nil
}

// pdfDocument extracts a PDF's text layer — PDFs skip the HTML cascade.
func (f *fetcher) pdfDocument(pg *fetched) (*Document, error) {
	text, err := pdfText(pg.body)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: pdf: %w", f.freq.URL, err)
	}
	return &Document{
		URL: f.freq.URL, FinalURL: pg.finalURL.String(), StatusCode: pg.status,
		Title: path.Base(pg.finalURL.Path), Extractor: "pdf", TierUsed: "http",
		Markdown: text, TextLength: len(text), Extracted: true,
		DurationMs: time.Since(f.started).Milliseconds(),
	}, nil
}

// rawCodeDocument wraps a GitHub raw file as a fenced code block.
func (f *fetcher) rawCodeDocument(doc *Document, finalURL *url.URL, body []byte) {
	doc.Title = path.Base(finalURL.Path)
	doc.Extractor = "raw"
	fence := fenceFor(string(body))
	doc.Markdown = fence + langHint(finalURL.Path) + "\n" + string(body) + "\n" + fence
	doc.TextLength = len(doc.Markdown)
	doc.TierUsed = "http"
}

// extract turns the decoded body into markdown + metadata.
func (f *fetcher) extract(ctx context.Context, doc *Document, kind contentKind, decoded []byte, finalURL *url.URL) (*Document, error) {
	switch {
	case kind == kindMarkdown || kind == kindText:
		f.extractPlain(doc, kind, decoded)
		return doc, nil
	case f.freq.Render:
		return f.extractRendered(ctx, doc)
	default:
		return f.extractHTML(ctx, doc, decoded, finalURL)
	}
}

// extractPlain handles edge markdown / plain text: the origin volunteered
// ready text — text/markdown via content negotiation (Cloudflare "Markdown
// for Agents"), or text/plain (Vercel serves negotiated markdown that way,
// and .txt files are already content). The server did our job.
func (f *fetcher) extractPlain(doc *Document, kind contentKind, decoded []byte) {
	doc.Extracted = true
	doc.Markdown = strings.TrimSpace(string(decoded))
	doc.Title = markdownTitle(doc.Markdown)
	doc.TextLength = len(doc.Markdown)
	if kind == kindMarkdown {
		doc.Extractor = "edge-markdown"
		doc.AgentReady = &AgentReady{MarkdownNative: true}
	} else {
		doc.Extractor = "text-plain"
	}
}

// extractRendered always renders (the caller asked for a browser).
func (f *fetcher) extractRendered(ctx context.Context, doc *Document) (*Document, error) {
	rendered, err := renderPage(ctx, req2render(f.freq, f.jar))
	if err != nil {
		return nil, fmt.Errorf("fetch %s: render: %w", f.freq.URL, err)
	}
	if rdoc := docFromRendered(doc, rendered, f.freq, f.jar); len(rdoc.Markdown) > len(doc.Markdown) {
		doc = rdoc
	}
	f.markRendered(doc, rendered.Engine)
	return doc, nil
}

// extractHTML parses the page once, then scopes, extracts and — when the
// result looks like an empty JS shell and AutoRender is on — escalates to
// the browser.
func (f *fetcher) extractHTML(ctx context.Context, doc *Document, decoded []byte, finalURL *url.URL) (*Document, error) {
	page, err := parsePage(decoded)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: parse html: %w", f.freq.URL, err)
	}
	if f.freq.WantAnchors {
		doc.Anchors = page.anchors(finalURL) // before scoping prunes the nav
	}
	scoped, err := page.scope(f.freq.IncludeSelectors, f.freq.ExcludeSelectors)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", f.freq.URL, err)
	}
	if f.freq.WantHTML {
		doc.HTML = string(decoded)
		if scoped != page {
			doc.HTML = scoped.htmlString()
		}
	}
	if _, err := extractFromDOM(doc, scoped, finalURL, f.freq.Raw, f.freq.WantBrand); err != nil {
		return nil, err
	}
	needs := NeedsRender(decoded, len(doc.Markdown))
	if !f.freq.AutoRender || !needs {
		doc.NeedsRender = needs
		return doc, nil
	}
	rendered, err := renderPage(ctx, req2render(f.freq, f.jar))
	if err != nil {
		doc.NeedsRender = true
		return doc, nil
	}
	rdoc := docFromRendered(doc, rendered, f.freq, f.jar)
	if len(rdoc.Markdown) <= len(doc.Markdown) {
		doc.NeedsRender = true
		return doc, nil
	}
	f.markRendered(rdoc, rendered.Engine)
	return rdoc, nil
}

// finish runs the output stages on a fully extracted document.
func (f *fetcher) finish(ctx context.Context, doc *Document, pg *fetched, decoded []byte, llms func() bool) {
	f.postProcess(ctx, doc, decoded)
	f.enrich(ctx, doc, pg, llms)
}

// postProcess derives the optional views of the markdown the caller asked
// for: fit, links, images, reference summary, source, LLM summary, tokens
// and RAG chunks.
func (f *fetcher) postProcess(ctx context.Context, doc *Document, decoded []byte) {
	freq := f.freq
	if freq.Fit != "" && doc.Markdown != "" {
		doc.FitMarkdown = FitMarkdown(doc.Markdown, freq.Fit)
	}
	if freq.WantLinks || freq.LinkSummary {
		doc.Links = extractLinks(doc.Markdown, doc.FinalURL)
	}
	if freq.WantImages || freq.LinkSummary {
		doc.Images = extractImages(doc.Markdown)
	}
	if freq.LinkSummary {
		doc.Markdown = RefSummary(doc.Markdown, doc.Links, doc.Images)
	}
	if freq.WantHTML && doc.HTML == "" {
		doc.HTML = string(decoded)
	}
	if freq.Summary && doc.Markdown != "" {
		doc.Summary, _ = Summarize(ctx, doc.Markdown) // best effort
	}
	doc.EstTokens = estTokens(doc.Markdown)
	if freq.WantChunks {
		doc.Chunks = ChunkMarkdown(doc.Markdown)
	}
}

// enrich attaches host-level metadata and applies output policy: llms.txt
// (only if its probe answered in time), the agent-ready report, warnings
// for options that never ran, PII redaction and the wall-clock duration.
func (f *fetcher) enrich(ctx context.Context, doc *Document, pg *fetched, llms func() bool) {
	if llms != nil {
		doc.LLMSTxt = llms()
	}
	if f.freq.WantAgentReady {
		probeAgentReady(ctx, hostProber{client: f.probe, robots: robotsFor(f.freq.Policy)}, pg.finalURL, doc, pg.header)
	}
	if doc.TierUsed == "http" || doc.TierUsed == "tls" {
		if ig := ignoredRenderOpts(f.freq); len(ig) > 0 {
			doc.Warnings = append(doc.Warnings,
				"render options ignored — no browser ran (set render/auto_render): "+strings.Join(ig, ", "))
		}
	}
	if f.freq.RedactPII {
		doc.Redact()
	}
	doc.DurationMs = time.Since(f.started).Milliseconds()
}

// robotsCheckers shares one RobotsChecker (and its cache) per policy.
var robotsCheckers = newLRU[*netguard.Policy, *RobotsChecker](16, nil)

func robotsFor(p *netguard.Policy) *RobotsChecker {
	return robotsCheckers.GetOrAdd(p, func() *RobotsChecker { return NewGuardedRobotsChecker(p) })
}
