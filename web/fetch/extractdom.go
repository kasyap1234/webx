package fetch

// extractdom.go — the extraction cascade (readability → trafilatura →
// full-page conversion) plus the DOM-derived metadata, all driven from one
// parsed pageDOM.

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	readability "codeberg.org/readeck/go-readability/v2"
	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	trafilatura "github.com/markusmobius/go-trafilatura"
	"golang.org/x/net/html"
)

const (
	thinMarkdownChars  = 500  // readability output shorter than this earns a second opinion
	minMarkdownQuality = 0.45 // prose fraction below this reads as link salad
)

// extractFromHTML parses an already-downloaded, charset-decoded HTML body
// and runs the cascade — the entry point for callers that hold bytes, not a
// DOM (ExtractFromBody, Common Crawl WARC records).
func extractFromHTML(doc *Document, decoded []byte, finalURL *url.URL, raw, wantBrand bool) (*Document, error) {
	page, err := parsePage(decoded)
	if err != nil {
		return nil, fmt.Errorf("extract %s: parse html: %w", finalURL, err)
	}
	return extractFromDOM(doc, page, finalURL, raw, wantBrand)
}

// extractFromDOM fills doc from one parsed page. Readability and
// trafilatura clone the tree internally, so page stays pristine for the
// metadata passes that follow — nothing here re-parses the HTML.
func extractFromDOM(doc *Document, page *pageDOM, finalURL *url.URL, raw, wantBrand bool) (*Document, error) {
	domain := finalURL.Scheme + "://" + finalURL.Host
	if !raw {
		extractReadability(doc, page.root, finalURL, domain)
		if len(strings.TrimSpace(doc.Markdown)) < thinMarkdownChars || mdQuality(doc.Markdown) < minMarkdownQuality {
			extractTrafilatura(doc, page.root, finalURL, domain)
		}
	}
	if doc.Markdown == "" {
		// Last resort: convert the whole page. Done on a copy so the
		// metadata passes below always see an untouched tree.
		md, err := htmltomarkdown.ConvertNode(cloneTree(page.root), converter.WithDomain(domain))
		if err != nil {
			return nil, fmt.Errorf("extract %s: convert to markdown: %w", finalURL, err)
		}
		doc.Markdown = string(md)
	}

	doc.Markdown = stripDataURIs(doc.Markdown)     // base64 images are pure token waste
	doc.Markdown = stripHTMLComments(doc.Markdown) // <!-- --> is template junk, not content
	doc.Markdown = stripLinkClusters(doc.Markdown) // nav/infobox link soup + footnote chrome
	if doc.Title == "" {
		doc.Title = page.title()
	}
	if ents := ldFromDoc(page.doc); len(ents) > 0 {
		doc.JSONLD = ents
	}
	if wantBrand {
		doc.Brand = brandFromNode(page.root, finalURL.String())
	}
	doc.Warnings = append(doc.Warnings, injectionWarnings(page, doc.Markdown)...)
	doc.TextLength = len(doc.Markdown)
	return doc, nil
}

// extractReadability is pass 1: best fidelity on articles.
func extractReadability(doc *Document, root *html.Node, finalURL *url.URL, domain string) {
	article, err := readability.FromDocument(root, finalURL)
	if err != nil || article.Node == nil {
		return
	}
	if md, cerr := htmltomarkdown.ConvertNode(article.Node, converter.WithDomain(domain)); cerr == nil && strings.TrimSpace(string(md)) != "" {
		doc.Markdown = string(md)
		doc.Extracted = true
		doc.Extractor = "readability"
	}
	doc.Title = article.Title()
	doc.Byline = article.Byline()
	doc.Excerpt = article.Excerpt()
	doc.SiteName = article.SiteName()
	doc.Language = article.Language()
}

// extractTrafilatura is pass 2: broader coverage on docs/technical pages
// (EnableFallback runs readability + dom-distiller internally too). It runs
// when readability returned little OR low-quality boilerplate — link/nav-
// heavy markdown reads long but isn't content — and only replaces the
// markdown when it found more.
func extractTrafilatura(doc *Document, root *html.Node, finalURL *url.URL, domain string) {
	tr, err := trafilatura.ExtractDocument(root, trafilatura.Options{
		OriginalURL:     finalURL,
		EnableFallback:  true,
		ExcludeComments: true,
	})
	if err != nil || tr.ContentNode == nil {
		return
	}
	if md, cerr := htmltomarkdown.ConvertNode(tr.ContentNode, converter.WithDomain(domain)); cerr == nil &&
		len(strings.TrimSpace(string(md))) > len(strings.TrimSpace(doc.Markdown)) {
		doc.Markdown = string(md)
		doc.Extracted = true
		doc.Extractor = "trafilatura"
	}
	fillIfEmpty(&doc.Title, tr.Metadata.Title)
	fillIfEmpty(&doc.Byline, tr.Metadata.Author)
	fillIfEmpty(&doc.Excerpt, tr.Metadata.Description)
	fillIfEmpty(&doc.SiteName, tr.Metadata.Sitename)
	fillIfEmpty(&doc.Language, tr.Metadata.Language)
	if doc.Published == "" && !tr.Metadata.Date.IsZero() {
		doc.Published = tr.Metadata.Date.Format("2006-01-02")
	}
}

func fillIfEmpty(dst *string, v string) {
	if *dst == "" {
		*dst = v
	}
}

// mdQuality scores extracted markdown 0–1: the fraction of characters that
// are prose rather than link/image syntax or nav debris. Readability leaks
// boilerplate on tag/listing pages — those score low and get a second
// extraction attempt instead of shipping link salad as content.
var mdInlineRe = regexp.MustCompile(`!?\[[^\]]*\]\([^)]*\)|<[^>]+>`)

func mdQuality(md string) float64 {
	var total, prose float64
	for ln := range linesOf(md) {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		total += float64(len(ln))
		stripped := strings.TrimSpace(mdInlineRe.ReplaceAllString(ln, ""))
		prose += float64(len(stripped))
	}
	if total == 0 {
		return 0
	}
	return prose / total
}

// ExtractFromBody exposes the extraction cascade for callers that already
// hold an HTML body — Common Crawl WARC records, test fixtures, caches.
func ExtractFromBody(body []byte, contentType, finalURL string) (*Document, error) {
	u, err := url.Parse(finalURL)
	if err != nil {
		return nil, err
	}
	decoded, err := decodeCharset(body, contentType)
	if err != nil {
		return nil, fmt.Errorf("decode charset: %w", err)
	}
	doc := &Document{URL: finalURL, FinalURL: finalURL}
	return extractFromHTML(doc, decoded, u, false, false)
}
