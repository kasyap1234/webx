package fetch

// dom.go — parse-once page model. Every DOM-based analysis (title, JSON-LD,
// injection scan, brand, anchors, selector scoping) used to re-parse the
// page's HTML; the page is now parsed exactly once into a pageDOM that all
// of them read. Readability and trafilatura clone the tree internally, so
// handing them p.root leaves it intact for the analyses.

import (
	"bytes"
	"fmt"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

// pageDOM is one parsed HTML document plus a goquery view over the same
// nodes (no second parse).
type pageDOM struct {
	root *html.Node
	doc  *goquery.Document
}

func parsePage(body []byte) (*pageDOM, error) {
	root, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	return newPageDOM(root), nil
}

func newPageDOM(root *html.Node) *pageDOM {
	return &pageDOM{root: root, doc: goquery.NewDocumentFromNode(root)}
}

// title is the document <title>, whitespace-trimmed.
func (p *pageDOM) title() string {
	return strings.TrimSpace(p.doc.Find("title").First().Text())
}

// comments returns the text of every HTML comment node.
func (p *pageDOM) comments() []string {
	var out []string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.CommentNode {
			out = append(out, n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(p.root)
	return out
}

// anchors returns the page's <a href> targets as absolute http(s) URLs,
// fragment-stripped, deduplicated in document order, with asset links
// (images, scripts, fonts, archives) dropped. Taken from the raw DOM so
// navigation links readability would discard are still discovered, and
// image URLs never leak in from converted markdown. A <base href> is
// honored.
func (p *pageDOM) anchors(pageURL *url.URL) []string {
	base := pageURL
	if href, ok := p.doc.Find("base[href]").First().Attr("href"); ok {
		if b, err := pageURL.Parse(href); err == nil {
			base = b
		}
	}
	seen := map[string]struct{}{}
	var out []string
	p.doc.Find("a[href]").Each(func(_ int, a *goquery.Selection) {
		href, _ := a.Attr("href")
		u, err := base.Parse(strings.TrimSpace(href))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || !isPagePath(u.Path) {
			return
		}
		u.Fragment, u.RawFragment = "", ""
		link := u.String()
		if _, dup := seen[link]; dup {
			return
		}
		seen[link] = struct{}{}
		out = append(out, link)
	})
	return out
}

// scope narrows the document to the caller's selectors before extraction:
//   - include: keep only elements matching any include selector (Jina's
//     X-Target-Selector / Firecrawl's includeTags) — "just the API table".
//   - exclude: delete elements matching any exclude selector (X-Remove-Selector
//     / excludeTags) — strip nav, cookie bars, footers readability kept.
//
// Include builds a fresh document from clones of the matches; exclude then
// prunes it. With neither, p is returned unchanged. Excludes mutate the
// tree, so callers must take any whole-page data (anchors) first.
func (p *pageDOM) scope(include, exclude []string) (*pageDOM, error) {
	if len(include) == 0 && len(exclude) == 0 {
		return p, nil
	}
	root := p.root
	if len(include) > 0 {
		var err error
		if root, err = includeOnly(p.root, include); err != nil {
			return nil, err
		}
	}
	for _, sel := range exclude {
		matcher, err := cascadia.Compile(sel)
		if err != nil {
			return nil, fmt.Errorf("exclude selector %q: %w", sel, err)
		}
		for _, n := range matcher.MatchAll(root) {
			if n.Parent != nil {
				n.Parent.RemoveChild(n)
			}
		}
	}
	if root == p.root {
		return p, nil
	}
	return newPageDOM(root), nil
}

// includeOnly builds <html><body>…matches…</body></html> from deep copies
// of every element matching an include selector.
func includeOnly(root *html.Node, include []string) (*html.Node, error) {
	doc := &html.Node{Type: html.DocumentNode}
	htmlEl := &html.Node{Type: html.ElementNode, Data: "html"}
	body := &html.Node{Type: html.ElementNode, Data: "body"}
	doc.AppendChild(htmlEl)
	htmlEl.AppendChild(body)
	for _, sel := range include {
		matcher, err := cascadia.Compile(sel)
		if err != nil {
			return nil, fmt.Errorf("include selector %q: %w", sel, err)
		}
		for _, n := range matcher.MatchAll(root) {
			body.AppendChild(cloneTree(n))
		}
	}
	if body.FirstChild == nil {
		return nil, fmt.Errorf("include selectors matched nothing — page structure may differ (selectors: %s)", strings.Join(include, ", "))
	}
	return doc, nil
}

// cloneTree deep-copies n and its descendants (detached, no parent).
func cloneTree(n *html.Node) *html.Node {
	c := &html.Node{
		Type: n.Type, DataAtom: n.DataAtom, Data: n.Data, Namespace: n.Namespace,
		Attr: append([]html.Attribute(nil), n.Attr...),
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		c.AppendChild(cloneTree(ch))
	}
	return c
}

// htmlString serializes the (possibly scoped) document.
func (p *pageDOM) htmlString() string {
	var b strings.Builder
	if err := html.Render(&b, p.root); err != nil {
		return ""
	}
	return b.String()
}
