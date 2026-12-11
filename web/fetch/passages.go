package fetch

// passages.go — markdown → addressable passages for highlights. Unlike
// ChunkMarkdown (RAG-sized sections), passages are the smallest units that
// still read on their own: one to three sentences, a whole fenced code
// block, one table row (with its header) or one list item. Each carries
// its heading path so a lone passage keeps its context.

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxPassageSentences = 3
	passageTargetChars  = 420  // a sentence group stops growing past this
	longItemChars       = 600  // list items beyond this are split like prose
	maxCodeChars        = 3000 // code blocks beyond this split at line boundaries
)

type passage struct {
	text string
	path string // "Guide > Install > Linux"
}

// segmentPassages splits markdown into passages in document order. Prose,
// code and list passages are verbatim substrings of md; table passages are
// header + separator + one row, so a row never loses its column names.
func segmentPassages(md string) []passage {
	var s segmenter
	for line := range linesOf(md) {
		s.feed(line)
	}
	s.flushAll()
	return s.out
}

type segmenter struct {
	out  []passage
	path []string

	para []string // current paragraph lines
	item []string // current list item lines

	fence fenceTracker
	code  []string // fence lines, opener first

	tableHead []string // header row + separator, once seen
}

func (s *segmenter) feed(line string) {
	if s.fence.in() {
		s.code = append(s.code, line)
		if s.fence.step(line) {
			s.emitCode()
		}
		return
	}
	t := strings.TrimSpace(line)
	switch {
	case t == "":
		s.flushText()
		s.tableHead = nil
	case fenceOpens(line):
		s.flushAll()
		s.fence.step(line)
		s.code = []string{line}
	case mdHeadingRe.MatchString(line):
		s.flushAll()
		m := mdHeadingRe.FindStringSubmatch(line)
		s.path = pushHeading(s.path, len(m[1]), m[2])
	case strings.HasPrefix(t, "|"):
		s.flushText()
		s.feedTableLine(line, t)
	case isListItem(t):
		s.flushText()
		s.tableHead = nil
		s.item = []string{line}
	case len(s.item) > 0: // indented or lazy continuation of the open item
		s.item = append(s.item, line)
	default:
		s.tableHead = nil
		s.para = append(s.para, line)
	}
}

func (s *segmenter) flushAll() {
	s.flushText()
	s.tableHead = nil
	if s.fence.in() { // unterminated fence: keep what we have
		s.fence = fenceTracker{}
		s.emitCode()
	}
}

func (s *segmenter) flushText() {
	if len(s.para) > 0 {
		s.emitProse(strings.Join(s.para, "\n"))
		s.para = s.para[:0]
	}
	if len(s.item) > 0 {
		text := strings.Join(s.item, "\n")
		if len(text) > longItemChars {
			s.emitProse(text)
		} else {
			s.emit(text)
		}
		s.item = s.item[:0]
	}
}

func (s *segmenter) emit(text string) {
	text = strings.TrimSpace(text)
	if !hasContent(text) {
		return // separators, bare punctuation
	}
	s.out = append(s.out, passage{text: text, path: strings.Join(s.path, " > ")})
}

func (s *segmenter) emitProse(text string) {
	for _, g := range groupSentences(text) {
		s.emit(g)
	}
}

// feedTableLine tracks "header, separator, rows…": every data row becomes a
// passage prefixed with the header so it stays self-describing. A table
// without a separator row degrades to one passage per line.
func (s *segmenter) feedTableLine(line, t string) {
	switch {
	case s.tableHead == nil:
		s.tableHead = []string{line}
	case len(s.tableHead) == 1 && isTableSeparator(t):
		s.tableHead = append(s.tableHead, line)
	case len(s.tableHead) == 1: // no separator — header-less pipe text
		s.emit(s.tableHead[0])
		s.tableHead = nil
		s.emit(line)
	default:
		s.emit(strings.Join(s.tableHead, "\n") + "\n" + line)
	}
}

// emitCode emits a fenced block whole; blocks over maxCodeChars split at
// line boundaries, each part re-fenced so it still renders as code.
func (s *segmenter) emitCode() {
	lines := s.code
	s.code = nil
	whole := strings.Join(lines, "\n")
	if len(whole) <= maxCodeChars || len(lines) < 3 {
		s.emit(whole)
		return
	}
	open := lines[0]
	body := lines[1:]
	closing := strings.TrimLeft(open, " \t")
	closing = closing[:len(closing)-len(strings.TrimLeft(closing, closing[:1]))] // same char, same length as the opener
	if last := body[len(body)-1]; isFenceCloser(open, last) {
		closing, body = last, body[:len(body)-1]
	}
	var part []string
	size := 0
	flush := func() {
		if len(part) > 0 {
			s.emit(open + "\n" + strings.Join(part, "\n") + "\n" + closing)
			part, size = part[:0], 0
		}
	}
	for _, l := range body {
		if size+len(l)+1 > maxCodeChars {
			flush()
		}
		part = append(part, l)
		size += len(l) + 1
	}
	flush()
}

// fenceOpens reports whether line opens a fenced code block.
func fenceOpens(line string) bool {
	var f fenceTracker
	return f.step(line)
}

// isFenceCloser reports whether line closes the fence opened by open.
func isFenceCloser(open, line string) bool {
	var f fenceTracker
	return f.step(open) && f.step(line)
}

// isListItem matches "- x", "* x", "+ x" and "1. x" / "1) x" markers.
func isListItem(t string) bool {
	if len(t) >= 2 && (t[0] == '-' || t[0] == '*' || t[0] == '+') && t[1] == ' ' {
		return true
	}
	i := 0
	for i < len(t) && t[i] >= '0' && t[i] <= '9' {
		i++
	}
	return i > 0 && i < len(t)-1 && (t[i] == '.' || t[i] == ')') && t[i+1] == ' '
}

// isTableSeparator matches the "| --- | :-: |" row under a table header.
func isTableSeparator(t string) bool {
	return strings.Trim(t, "|-: \t") == "" && strings.Contains(t, "-")
}

// hasContent reports whether text holds any letter or digit.
func hasContent(text string) bool {
	return strings.IndexFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0
}

// groupSentences splits prose into verbatim runs of up to three sentences
// (and ~passageTargetChars), the granularity highlights are ranked at.
func groupSentences(text string) []string {
	spans := sentenceSpans(text)
	var out []string
	for i := 0; i < len(spans); {
		start, end, n := spans[i][0], spans[i][1], 1
		for i+n < len(spans) && n < maxPassageSentences && spans[i+n][1]-start <= passageTargetChars {
			end = spans[i+n][1]
			n++
		}
		out = append(out, text[start:end])
		i += n
	}
	return out
}

// abbreviations whose trailing period does not end a sentence.
var abbreviations = map[string]bool{
	"e.g": true, "i.e": true, "vs": true, "etc": true, "cf": true, "fig": true,
	"mr": true, "mrs": true, "ms": true, "dr": true, "approx": true, "inc": true, "no": true,
}

// sentenceSpans returns [start,end) byte offsets of each sentence in text,
// surrounding whitespace excluded. Inline code never ends a sentence, and
// a period only does when followed by whitespace and a non-lowercase start
// ("e.g. foo", "v1.2", "3.5" stay intact). CJK terminators need no space.
func sentenceSpans(text string) [][2]int {
	var spans [][2]int
	start, inCode := -1, false
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if start < 0 {
			if unicode.IsSpace(r) {
				i += size
				continue
			}
			start = i
		}
		switch {
		case r == '`':
			inCode = !inCode
		case inCode:
		case r == '。' || r == '！' || r == '？':
			spans = append(spans, [2]int{start, i + size})
			start = -1
		case r == '.' || r == '!' || r == '?':
			j := i + size
			for j < len(text) && strings.IndexByte(`.!?)]"'`, text[j]) >= 0 {
				j++
			}
			if sentenceBreak(text, start, i, j, r) {
				spans = append(spans, [2]int{start, j})
				start = -1
			}
			i = j
			continue
		}
		i += size
	}
	if start >= 0 {
		if end := len(strings.TrimRightFunc(text, unicode.IsSpace)); end > start {
			spans = append(spans, [2]int{start, end})
		}
	}
	return spans
}

// sentenceBreak decides whether the terminator at text[at] (run ends at
// end) closes a sentence that began at start.
func sentenceBreak(text string, start, at, end int, term rune) bool {
	if end < len(text) {
		if r, _ := utf8.DecodeRuneInString(text[end:]); !unicode.IsSpace(r) {
			return false
		}
	}
	if term != '.' {
		return true
	}
	word := strings.ToLower(lastWord(text[start:at]))
	if abbreviations[word] || utf8.RuneCountInString(word) == 1 && unicode.IsLetter([]rune(word)[0]) {
		return false
	}
	rest := strings.TrimLeftFunc(text[end:], unicode.IsSpace)
	if rest == "" {
		return true
	}
	next, _ := utf8.DecodeRuneInString(rest)
	return !unicode.IsLower(next)
}

func lastWord(s string) string {
	i := strings.LastIndexFunc(s, unicode.IsSpace)
	return strings.Trim(s[i+1:], `("'*_`)
}
