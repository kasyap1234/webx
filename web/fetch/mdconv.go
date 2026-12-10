package fetch

// mdconv.go — the shared HTML→Markdown converter. Built once: plugin
// registration and rule compilation are not free, and conversion is
// stateless so one instance serves every goroutine.

import (
	"sync"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"golang.org/x/net/html"
)

var mdConverter = sync.OnceValue(func() *converter.Converter {
	return converter.NewConverter(converter.WithPlugins(
		base.NewBasePlugin(),
		commonmark.NewCommonmarkPlugin(),
		// GFM tables: header-less tables get their first row promoted (GFM
		// requires a header), padding is minimal to save tokens.
		table.NewTablePlugin(
			table.WithHeaderPromotion(true),
			table.WithCellPaddingBehavior(table.CellPaddingBehaviorMinimal),
		),
	))
})

// htmlToMarkdown converts a DOM subtree; domain resolves relative URLs.
func htmlToMarkdown(n *html.Node, domain string) ([]byte, error) {
	return mdConverter().ConvertNode(n, converter.WithDomain(domain))
}
