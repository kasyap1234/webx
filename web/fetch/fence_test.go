package fetch

import (
	"net/url"
	"strings"
	"testing"
)

func TestFenceTracker(t *testing.T) {
	for _, c := range []struct {
		name  string
		lines []string
		want  []bool // step() result per line
		endIn bool
	}{
		{"simple", []string{"```go", "x", "```"}, []bool{true, false, true}, false},
		{"longer opener needs longer closer", []string{"````", "```", "x", "````"}, []bool{true, false, false, true}, false},
		{"closer may be longer", []string{"```", "x", "`````"}, []bool{true, false, true}, false},
		{"tilde not closed by backtick", []string{"~~~", "```", "~~~"}, []bool{true, false, true}, false},
		{"closer has no info string", []string{"```", "```js", "```"}, []bool{true, false, true}, false},
		{"backtick info string with backtick is not a fence", []string{"``` a`b", "x"}, []bool{false, false}, false},
		{"two backticks is inline code", []string{"``x``"}, []bool{false}, false},
		{"unterminated", []string{"```", "x"}, []bool{true, false}, true},
	} {
		var f fenceTracker
		for i, l := range c.lines {
			if got := f.step(l); got != c.want[i] {
				t.Errorf("%s: step(%q) = %v, want %v", c.name, l, got, c.want[i])
			}
		}
		if f.in() != c.endIn {
			t.Errorf("%s: in() = %v at end, want %v", c.name, f.in(), c.endIn)
		}
	}
}

func TestSegmentNestedFenceStaysWhole(t *testing.T) {
	md := "# Doc\n\n````md\nExample:\n```go\nfmt.Println()\n```\n# not a heading\n````\n\nAfter the block."
	var code *passage
	ps := segmentPassages(md)
	for i := range ps {
		if strings.HasPrefix(ps[i].text, "````md") {
			code = &ps[i]
		}
	}
	if code == nil || !strings.Contains(code.text, "# not a heading") || !strings.HasSuffix(code.text, "````") {
		t.Fatalf("nested fence split early: %+v", ps)
	}
	for _, p := range ps {
		if strings.Contains(p.path, "not a heading") {
			t.Fatalf("fenced heading leaked into path: %+v", p)
		}
	}
}

func TestSegmentListThenParagraphIsNotContinuation(t *testing.T) {
	ps := segmentPassages("- one item\n\nA standalone paragraph.")
	if len(ps) != 2 || strings.Contains(ps[1].text, "one item") {
		t.Fatalf("paragraph after list item must stand alone: %+v", ps)
	}
}

func TestSplitCodeBlockRefencedConsistently(t *testing.T) {
	var b strings.Builder
	b.WriteString("~~~\n")
	for range 400 {
		b.WriteString("line of code that is reasonably long to force a split\n")
	}
	ps := segmentPassages(b.String()) // unterminated tilde fence
	if len(ps) < 2 {
		t.Fatalf("expected the block to split, got %d", len(ps))
	}
	for _, p := range ps {
		if !strings.HasPrefix(p.text, "~~~\n") || !strings.HasSuffix(p.text, "\n~~~") {
			t.Fatalf("part not re-fenced with the opener's fence: %q...", p.text[:20])
		}
	}
}

func TestChunkMarkdownHeadingInsideLongFence(t *testing.T) {
	md := "# Top\n\n````\n```\n# inside\n```\n````\n\n## Real\n\ntext"
	for _, c := range ChunkMarkdown(md) {
		if strings.Contains(c.HeadingPath, "inside") {
			t.Fatalf("fenced heading became a breadcrumb: %+v", c)
		}
	}
}

func TestRawCodeDocumentFenceOutlivesBody(t *testing.T) {
	body := "# x\n```\ninner\n````\nmore\n"
	var f fetcher
	doc := &Document{}
	f.rawCodeDocument(doc, &url.URL{Path: "/README.md"}, []byte(body))
	fence := "`````"
	if !strings.HasPrefix(doc.Markdown, fence) || !strings.HasSuffix(doc.Markdown, "\n"+fence) {
		t.Fatalf("fence must exceed the longest backtick run: %q", doc.Markdown)
	}
	var tr fenceTracker
	closers := 0
	for _, l := range strings.Split(doc.Markdown, "\n") {
		if tr.step(l) && !tr.in() {
			closers++
		}
	}
	if closers != 1 || tr.in() {
		t.Fatalf("body closed the fence early: %d closers", closers)
	}
}

func TestStripHTMLCommentsUnterminatedKeepsDocument(t *testing.T) {
	md := "Intro line.\n\ntext <!-- never closed\nSecond paragraph.\n\nThird."
	got := stripHTMLComments(md)
	if !strings.Contains(got, "Intro line.") || !strings.Contains(got, "Second paragraph.") || !strings.Contains(got, "Third.") {
		t.Fatalf("unterminated comment emptied the document: %q", got)
	}
	if got := stripHTMLComments("a <!-- x --> b\n<!--\nmulti\n-->\nc"); got != "a  b\n\n\n\nc" && !strings.Contains(got, "a  b") {
		t.Fatalf("terminated comments must still be stripped: %q", got)
	}
	if got := stripHTMLComments("a <!-- x --> b\n<!--\nmulti\n-->\nc"); strings.Contains(got, "multi") || strings.Contains(got, "<!--") {
		t.Fatalf("comment text survived: %q", got)
	}
}

func TestLinkSoupKeepsPipeTableRows(t *testing.T) {
	row := "| [a](http://a.x) | [b](http://b.x) | [c](http://c.x) | [d](http://d.x) |"
	md := "| A | B | C | D |\n|---|---|---|---|\n" + row
	if got := stripLinkClusters(md); !strings.Contains(got, row) {
		t.Fatalf("table row dropped as link soup: %q", got)
	}
}
