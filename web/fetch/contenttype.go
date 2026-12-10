package fetch

// contenttype.go — what did the server actually send? Content-type
// predicates, body sniffing, charset decoding and the small URL/markdown
// helpers the classify stage leans on.

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"

	"golang.org/x/net/html/charset"
)

// rewriteSiteURL maps known site URLs to raw content endpoints — GitHub blob
// pages are React UI chrome; the raw file is what agents actually want.
var ghBlobRe = regexp.MustCompile(`^https?://github\.com/([^/]+)/([^/]+)/blob/(.+)$`)

func rewriteSiteURL(u string) (string, bool) {
	if m := ghBlobRe.FindStringSubmatch(u); m != nil {
		return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s", m[1], m[2], m[3]), true
	}
	return u, false
}

var langByExt = map[string]string{
	".go": "go", ".py": "python", ".js": "javascript", ".mjs": "javascript",
	".ts": "typescript", ".tsx": "typescript", ".rs": "rust", ".rb": "ruby",
	".java": "java", ".c": "c", ".h": "c", ".cpp": "cpp", ".hpp": "cpp", ".cc": "cpp",
	".md": "markdown", ".json": "json", ".yaml": "yaml", ".yml": "yaml",
	".toml": "toml", ".sh": "bash", ".bash": "bash", ".sql": "sql",
}

func langHint(p string) string { return langByExt[path.Ext(p)] }

func isHTML(contentType string) bool {
	if contentType == "" {
		return true
	}
	return strings.Contains(contentType, "text/html") ||
		strings.Contains(contentType, "application/xhtml+xml")
}

// isMarkdown detects origin-served markdown (content-negotiation hits).
func isMarkdown(contentType string) bool {
	ct := strings.ToLower(contentType)
	return strings.Contains(ct, "text/markdown") || strings.Contains(ct, "text/x-markdown")
}

// isTextPlain detects plain-text responses — ambiguous but always
// content-extractable: Vercel serves markdown-negotiated pages as
// text/plain (react.dev), and .txt files are already the answer.
func isTextPlain(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(contentType), "text/plain")
}

// isGenericType reports content-types that carry no real type signal —
// missing headers and octet-stream. Only these get body-sniffed; a
// declared-but-wrong type stays an honest unsupported_type error.
func isGenericType(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	return ct == "" ||
		strings.HasPrefix(ct, "application/octet-stream") ||
		strings.HasPrefix(ct, "binary/octet-stream") ||
		strings.HasPrefix(ct, "application/x-unknown") ||
		strings.HasPrefix(ct, "application/download")
}

// sniffContentType maps a body to an extractable type via stdlib
// content-sniffing. "" means nothing we can do anything with.
func sniffContentType(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	ct := http.DetectContentType(body)
	switch {
	case strings.HasPrefix(ct, "text/html"), strings.Contains(ct, "xhtml"):
		return "text/html"
	case strings.HasPrefix(ct, "text/plain"):
		return "text/plain"
	case strings.HasPrefix(ct, "application/pdf"):
		return "application/pdf"
	default:
		return ""
	}
}

// markdownTitle lifts the first ATX heading — edge-markdown pages carry
// no <title>.
func markdownTitle(md string) string {
	for _, line := range strings.SplitN(md, "\n", 20) {
		if t, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
			return strings.TrimSpace(t)
		}
	}
	return ""
}

// decodeCharset converts an HTTP body to UTF-8 using the Content-Type
// charset, a BOM or <meta charset>. Never run it on browser-rendered HTML:
// Chrome serializes its DOM as UTF-8 already, so a second decode would
// mangle any page whose meta tag still names a legacy charset.
func decodeCharset(body []byte, contentType string) ([]byte, error) {
	r, err := charset.NewReader(bytes.NewReader(body), contentType)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}
