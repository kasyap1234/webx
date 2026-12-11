package fetch

import (
	"fmt"
	"iter"
	"regexp"
	"strings"
)

// linesOf yields md's lines without their terminating "\n". strings.Lines
// keeps the terminator, and re-appending "\n" per line doubled every
// newline in the output — splitting GFM tables and double-spacing code.
func linesOf(md string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for line := range strings.Lines(md) {
			if !yield(strings.TrimSuffix(line, "\n")) {
				return
			}
		}
	}
}

// fenceTracker follows CommonMark fenced code blocks line by line, shared by
// every markdown scanner so they agree on where code starts and ends: a
// fence opens with 3+ backticks or tildes (a backtick opener's info string
// may not contain a backtick) and closes only on a run of the same character
// at least as long as the opener, with nothing after it but whitespace.
// Leading indentation is tolerated so fences nested in list items count.
type fenceTracker struct {
	char byte // '`' or '~' while inside a fence
	size int  // opener length; 0 when outside
}

// in reports whether the tracker is inside a fenced block.
func (f *fenceTracker) in() bool { return f.size > 0 }

// step consumes one line and reports whether it is a fence delimiter (the
// opener or the closer). Lines inside the block that are not the closer
// report false; consult in() to tell code from prose.
func (f *fenceTracker) step(line string) bool {
	t := strings.TrimLeft(line, " \t")
	if t == "" || (t[0] != '`' && t[0] != '~') {
		return false
	}
	c := t[0]
	n := 0
	for n < len(t) && t[n] == c {
		n++
	}
	rest := t[n:]
	if f.size > 0 {
		if c == f.char && n >= f.size && strings.TrimSpace(rest) == "" {
			f.char, f.size = 0, 0
			return true
		}
		return false
	}
	if n < 3 || (c == '`' && strings.Contains(rest, "`")) {
		return false
	}
	f.char, f.size = c, n
	return true
}

// fenceFor returns a backtick fence longer than any backtick run in body.
func fenceFor(body string) string {
	longest, run := 0, 0
	for i := 0; i < len(body); i++ {
		if body[i] == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

// writeLine appends line plus exactly one newline.
func writeLine(b *strings.Builder, line string) {
	b.WriteString(line)
	b.WriteByte('\n')
}

// dataURIRe matches markdown images whose target is a data: URI — inline
// base64 is pure token waste for agents (and often megabytes of it).
var dataURIRe = regexp.MustCompile(`!\[[^\]]*\]\(data:[^)]*\)`)

// stripDataURIs removes base64-encoded images from markdown.
func stripDataURIs(md string) string {
	return dataURIRe.ReplaceAllString(md, "")
}

// stripHTMLComments removes <!-- --> comments outside fenced code blocks.
// Extractors leak template markers (<!--THE END-->, CMS guards) into
// markdown where they poison snippets, diffs and fit output; inside fences
// they may be genuine code samples and stay.
func stripHTMLComments(md string) string {
	var b strings.Builder
	b.Grow(len(md))
	var fence fenceTracker
	inComment := false
	// An opener with no closer is literal text, not a comment that swallows
	// the rest of the document: keep its raw text so it can be restored.
	var pending strings.Builder // raw text from the open "<!--" onward
	var openPrefix string       // output of the opener's line before "<!--"
	mark := 0                   // b.Len() before the opener's line
	for line := range linesOf(md) {
		if fence.step(line) || fence.in() {
			if inComment {
				writeLine(&pending, line)
			}
			writeLine(&b, line)
			continue
		}
		lineMark := b.Len()
		var out strings.Builder
		for rest := line; ; {
			if inComment {
				i := strings.Index(rest, "-->")
				if i < 0 {
					writeLine(&pending, rest)
					break
				}
				rest, inComment = rest[i+3:], false
				pending.Reset()
				continue
			}
			i := strings.Index(rest, "<!--")
			if i < 0 {
				out.WriteString(rest)
				break
			}
			out.WriteString(rest[:i])
			inComment = true
			pending.Reset()
			openPrefix, mark = out.String(), lineMark
			pending.WriteString(rest[i:])
			pending.WriteByte('\n')
			rest = rest[i+4:]
			// The raw tail was recorded whole; the scan below only looks for "-->".
			if j := strings.Index(rest, "-->"); j >= 0 {
				rest, inComment = rest[j+3:], false
				pending.Reset()
			} else {
				break
			}
		}
		writeLine(&b, out.String())
	}
	if inComment {
		head := b.String()[:mark]
		return strings.TrimRight(head+openPrefix+pending.String(), "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// footnoteRe matches [N]-style citation markers — [\[15\]](…), [\[edit\]](…),
// [\[citation needed\]](…). Converters escape the inner brackets as \[ \],
// so backslashes are optional in the pattern. Anchors wrapped in literal
// brackets are wiki/CMS footnote chrome, never prose.
var footnoteRe = regexp.MustCompile(`\[\\?\[[^\]]{1,20}\\?\]\]\([^)]*\)`)

// mdInlineLinkRe matches a single markdown link (not an image); [^)]* covers
// optional "title" attributes inside the parens.
var mdInlineLinkRe = regexp.MustCompile(`!?\[[^\]]*\]\([^)]*\)`)

// stripLinkClusters removes navigation/table-of-contents boilerplate that
// survives HTML→markdown conversion as "link soup" — blocks where link
// syntax crowds out any real prose. Two rules, both fence-aware:
//  1. footnote/citation markers [\[15\]](…) are stripped wherever they appear
//  2. non-list blocks that are ≥4 links and ≥85% link syntax are dropped
//     (infoboxes, inline nav menus); bullet lists are preserved because
//     docs index/TOC sections legitimately look like link lists
func stripLinkClusters(md string) string {
	var b strings.Builder
	b.Grow(len(md))
	var fence fenceTracker
	blanks := 0
	for line := range linesOf(md) {
		if fence.step(line) {
			blanks = 0
			writeLine(&b, line)
			continue
		}
		if fence.in() {
			writeLine(&b, line)
			continue
		}
		line = footnoteRe.ReplaceAllString(line, "")
		trim := strings.TrimSpace(line)
		if trim != "" && isLinkSoup(trim) {
			continue
		}
		if trim == "" && blanks > 0 {
			continue // collapse blank runs left by removed blocks
		}
		if trim == "" {
			blanks++
		} else {
			blanks = 0
		}
		writeLine(&b, line)
	}
	return strings.TrimRight(b.String(), "\n")
}

// isLinkSoup reports whether a line is ≥4 markdown links covering ≥85% of
// its text — the signature of nav menus and infobox blobs. List items and
// headings never qualify: leading -, *, digits, # are real structure.
func isLinkSoup(line string) bool {
	if strings.HasPrefix(line, "-") || strings.HasPrefix(line, "*") ||
		strings.HasPrefix(line, "#") || strings.HasPrefix(line, "|") ||
		line[0] >= '0' && line[0] <= '9' {
		return false
	}
	links := mdInlineLinkRe.FindAllString(line, -1)
	if len(links) < 4 {
		return false
	}
	linkLen := 0
	for _, l := range links {
		linkLen += len(l)
	}
	// whitespace doesn't count against density — nav lines pad with spaces
	dense := len(line) - strings.Count(line, " ") - strings.Count(line, "\t")
	return dense > 0 && float64(linkLen)/float64(dense) >= 0.85
}

var mdImageRe = regexp.MustCompile(`!\[([^\]]*)\]\((https?://[^\s)<>"']+)\)`)

// mdLinkRe (in fetch.go) matches non-image markdown links.
var mdPlainLinkRe = regexp.MustCompile(`(?:^|[\s(])\[([^\]]+)\]\((https?://[^\s)<>"']+)\)`)

// extractImages returns absolute image URLs + alt text found in markdown.
func extractImages(md string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range mdImageRe.FindAllStringSubmatch(md, -1) {
		u := m[2]
		if seen[u] {
			continue
		}
		seen[u] = true
		if alt := strings.TrimSpace(m[1]); alt != "" {
			out = append(out, u+" \""+alt+"\"")
		} else {
			out = append(out, u)
		}
	}
	return out
}

// RefSummary appends Jina-style aggregated reference blocks to the end of
// the document — one "## Links" / "## Images" numbered list so agents can
// cite or follow resources without re-parsing inline markdown.
func RefSummary(md string, links, images []string) string {
	var b strings.Builder
	b.WriteString(strings.TrimRight(md, "\n"))
	if len(links) > 0 {
		b.WriteString("\n\n## Links\n\n")
		for i, l := range links {
			fmt.Fprintf(&b, "[%d] %s\n", i+1, l)
		}
	}
	if len(images) > 0 {
		b.WriteString("\n## Images\n\n")
		for i, l := range images {
			fmt.Fprintf(&b, "[%d] %s\n", i+1, l)
		}
	}
	return b.String()
}
