package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/kasyap1234/webx/web/docs"
)

const defaultDocsTokens = 2000

var docsOutputSchema = object(props{
	"query": str("the query searched"),
	"results": arrOf(object(props{
		"lib":          str("library name"),
		"version":      str("library version the passage is from"),
		"ecosystem":    str("go | npm | pypi | crates"),
		"url":          str("source documentation URL"),
		"title":        str("page title"),
		"heading_path": str("section breadcrumb, e.g. 'Hooks > useEffect'"),
		"text":         str("the matching passage, markdown"),
		"est_tokens":   num("approximate tokens in text"),
		"score":        props{"type": "number", "description": "fused rank score"},
	}, "lib", "version", "url", "text"), "passages, best first"),
	"est_tokens": num("approximate tokens across all passages"),
	"hint":       str("what to do when nothing matched"),
}, "query", "results")

// docsTool searches the installed doc packs (see `webx docs sync`).
func docsTool() *Tool {
	return &Tool{
		Name: "webx_docs", Title: "Search library docs (version-exact, offline)", Default: true,
		Description: "Use FIRST for any question about a library, framework or API the project depends on — " +
			"signatures, options, usage, migration notes. Searches pre-built documentation packs pinned to " +
			"the exact versions in the project's lockfile, offline and in milliseconds, and returns " +
			"passages with heading path, source URL and version under a token budget. More accurate than " +
			"web search (right version, official docs only) and far cheaper than reading pages. Pass lib " +
			"(e.g. \"react\", \"fastapi\") to narrow. If nothing is installed, fall back to webx_search / " +
			"webx_read.",
		Input: object(props{
			"query":      str("what you need to know, e.g. \"useEffect cleanup function\""),
			"lib":        str("restrict to one library, e.g. \"react\" or \"github.com/spf13/cobra\""),
			"version":    str("restrict to a version or prefix, e.g. \"19\" (default: newest installed)"),
			"max_tokens": num(fmt.Sprintf("token budget for all passages (default %d)", defaultDocsTokens)),
		}, "query"),
		Output:      docsOutputSchema,
		Annotations: readOnlyLocal,
		Run:         runDocs,
	}
}

type docsOut struct {
	Query     string        `json:"query"`
	Results   []docs.Result `json:"results"`
	EstTokens int           `json:"est_tokens"`
	Hint      string        `json:"hint,omitempty"`
}

func runDocs(ctx context.Context, c *Call) (*ToolResult, error) {
	var a struct {
		Query     string `json:"query"`
		Lib       string `json:"lib"`
		Version   string `json:"version"`
		MaxTokens int    `json:"max_tokens"`
	}
	if err := c.bind(&a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Query) == "" {
		return nil, errRequired("query")
	}
	if a.MaxTokens <= 0 {
		a.MaxTokens = defaultDocsTokens
	}
	spec, err := docs.ParseSpec(a.Lib)
	if a.Lib != "" && err != nil {
		return nil, err
	}
	if a.Version == "" {
		a.Version = spec.Version // "react@19" in lib is accepted too
	}
	rs, err := docs.Store{Dir: docs.DefaultDir()}.Search(ctx, docs.SearchOptions{
		Query: a.Query, Lib: spec.Lib, Ecosystem: spec.Ecosystem, Version: a.Version, MaxTokens: a.MaxTokens,
	})
	if err != nil {
		return nil, err
	}
	out := docsOut{Query: a.Query, Results: rs}
	if out.Results == nil {
		out.Results = []docs.Result{}
	}
	var b strings.Builder
	for i, r := range rs {
		out.EstTokens += r.EstTokens
		head := r.HeadingPath
		if head == "" {
			head = r.Title
		}
		fmt.Fprintf(&b, "[%d] %s@%s — %s\n%s\n%s\n\n", i+1, r.Lib, r.Version, head, r.URL, r.Text)
	}
	if len(rs) == 0 {
		out.Hint = "no installed docs matched; run `webx docs sync` (or `webx docs pull <lib>`) in the project, or use webx_search"
		b.WriteString(out.Hint)
	}
	return &ToolResult{Text: strings.TrimSpace(b.String()), Structured: out}, nil
}
