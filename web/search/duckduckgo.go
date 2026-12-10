package search

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/kasyap1234/webx/web/fetch"
	"golang.org/x/net/html"
)

// duckduckgo scrapes the free html.duckduckgo.com endpoint — no key, but
// rate-limited, so failures are tolerated by the merger.
type duckduckgo struct{}

func (d *duckduckgo) Name() string { return "ddg" }

// ddgBudget is the total time the DDG fallback chain may spend.
const ddgBudget = 8 * time.Second

// ddgRetryDelay is the pause before the one same-endpoint retry.
const ddgRetryDelay = 1500 * time.Millisecond

func (d *duckduckgo) Search(ctx context.Context, req Request) ([]Result, error) {
	q := req.Query
	if req.Site != "" {
		q += " site:" + req.Site
	}
	// kl is DDG's region-language code. English-market regions pair the
	// country with -en (us-en, uk-en); elsewhere it's language=country
	// (de-de, fr-fr, jp-jp). "wt-wt" is DDG's explicit no-region value.
	kl := "us-en"
	if cc := strings.ToLower(req.Location); cc != "" {
		switch cc {
		case "us", "uk", "gb", "au", "ca", "nz", "ie":
			kl = cc + "-en"
		default:
			kl = cc + "-" + cc
		}
	}
	form := url.Values{"q": {q}, "kl": {kl}}

	// The whole fallback chain shares one budget: html -> html retry -> lite ->
	// Chrome fingerprint. Each hop is cheap when DDG answers and expensive when
	// it challenges, so cap the total instead of letting the hops add up.
	ctx, cancel := context.WithTimeout(ctx, ddgBudget)
	defer cancel()
	body, err := ddgFetch(ctx, form)
	if err != nil {
		return nil, err
	}
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("ddg: parse: %w", err)
	}
	return parseDDG(doc, d.Name()), nil
}

// ddgFetch walks the fallback chain under ctx's deadline.
func ddgFetch(ctx context.Context, form url.Values) ([]byte, error) {
	body, err := postForm(ctx, "https://html.duckduckgo.com/html/", form, nil)
	if err == nil {
		return body, nil
	}
	// DDG's html endpoint 202-challenges datacenter clients under load: back
	// off once (ctx-aware), then try the lite endpoint, which is less guarded.
	if sleepCtx(ctx, ddgRetryDelay) {
		if body, err = postForm(ctx, "https://html.duckduckgo.com/html/", form, nil); err == nil {
			return body, nil
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("ddg: %w (budget %s)", err, ddgBudget)
	}
	body, lerr := postForm(ctx, "https://lite.duckduckgo.com/lite/", form, nil)
	if lerr == nil {
		return body, nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("ddg: %w (lite: %v)", err, lerr)
	}
	// Last resort: real Chrome fingerprint + persistent session. The 202 is a
	// JA3 challenge, and this is what actually answers it.
	browser := fetch.Client(true, "ddg", 20*time.Second, "")
	body, berr := postFormWith(ctx, browser, "https://html.duckduckgo.com/html/", form, nil)
	if berr != nil {
		return nil, fmt.Errorf("ddg: %w (lite: %v)", berr, lerr)
	}
	return body, nil
}

// sleepCtx sleeps for d, returning false early if ctx ends first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// parseDDG extracts results from either DDG endpoint's markup. Snippets are
// matched to links by document structure, never by index: a result without a
// snippet (ads, instant answers) would otherwise shift every later pairing.
func parseDDG(doc *html.Node, source string) []Result {
	var links []*html.Node
	walk(doc, func(n *html.Node) {
		if isDDGLink(n) {
			links = append(links, n)
		}
	})
	results := make([]Result, 0, len(links))
	for _, a := range links {
		rawURL := decodeDDGLink(attr(a, "href"))
		if rawURL == "" {
			continue
		}
		r := Result{
			Title:   strings.Join(strings.Fields(textOf(a)), " "),
			URL:     rawURL,
			Sources: []string{source},
		}
		if sn := snippetFor(a); sn != nil {
			r.Snippet = strings.Join(strings.Fields(textOf(sn)), " ")
		}
		results = append(results, r)
	}
	return results
}

// The html endpoint uses result__a/result__snippet; lite uses
// result-link/result-snippet: accept both class sets.
func isDDGSnippet(n *html.Node) bool {
	return n.Type == html.ElementNode && (hasClass(n, "result__snippet") || hasClass(n, "result-snippet"))
}

func isDDGLink(n *html.Node) bool {
	return n.Type == html.ElementNode && n.Data == "a" && (hasClass(n, "result__a") || hasClass(n, "result-link"))
}

// snippetFor finds the snippet belonging to a result link. The result block
// is the highest ancestor holding exactly this one link (a div.result on the
// html endpoint, a tr on lite); the snippet is inside it or, for lite's
// row-per-field layout, in the sibling rows that follow before the next link.
func snippetFor(link *html.Node) *html.Node {
	block := link
	for p := link.Parent; p != nil && countMatches(p, isDDGLink) == 1; p = p.Parent {
		block = p
	}
	if sn := firstMatch(block, isDDGSnippet); sn != nil {
		return sn
	}
	for sib := block.NextSibling; sib != nil; sib = sib.NextSibling {
		if sib.Type != html.ElementNode {
			continue
		}
		if firstMatch(sib, isDDGLink) != nil {
			return nil // reached the next result without finding ours
		}
		if sn := firstMatch(sib, isDDGSnippet); sn != nil {
			return sn
		}
	}
	return nil
}

func countMatches(n *html.Node, pred func(*html.Node) bool) int {
	c := 0
	walk(n, func(x *html.Node) {
		if pred(x) {
			c++
		}
	})
	return c
}

func firstMatch(n *html.Node, pred func(*html.Node) bool) *html.Node {
	if pred(n) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if m := firstMatch(c, pred); m != nil {
			return m
		}
	}
	return nil
}

func textOf(n *html.Node) string {
	var b strings.Builder
	walk(n, func(c *html.Node) {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
	})
	return b.String()
}

// decodeDDGLink unwraps duckduckgo.com/l/?uddg=<target> redirect links.
func decodeDDGLink(href string) string {
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if uddg := u.Query().Get("uddg"); uddg != "" {
		return uddg
	}
	if u.Scheme == "http" || u.Scheme == "https" {
		return href
	}
	return ""
}
