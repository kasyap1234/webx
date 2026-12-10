package fetch

// chunks.go — RAG-ready output: markdown split on heading boundaries into
// breadcrumb-annotated chunks with token estimates (the Exa `context` /
// Jina-segment idea, deterministic and free).
import (
	"regexp"
	"strings"
)

// Chunk is one addressable piece of a document.
type Chunk struct {
	HeadingPath string `json:"heading_path,omitempty"` // "Guide > Install > Linux"
	Text        string `json:"text"`
	EstTokens   int    `json:"est_tokens"`
}

// estTokens is the honest cheap estimator: ~4 chars/token for English
// prose. Reported as an estimate, never billed as exact.
func estTokens(s string) int { return (len(s) + 3) / 4 }

var mdHeadingRe = regexp.MustCompile(`^(#{1,6})\s+(.*\S)\s*$`)

const (
	chunkTargetChars = 1400                 // ~350 tokens — RAG-friendly size
	chunkMaxChars    = chunkTargetChars * 2 // sections longer than this are split
)

// ChunkMarkdown splits markdown at heading boundaries, carrying a
// breadcrumb ("A > B > C") for each chunk; oversized sections split
// further at paragraph, line or sentence boundaries. Lines inside fenced
// code are never headings ("# comment" in a shell snippet is code).
// Order is document order.
func ChunkMarkdown(md string) []Chunk {
	var chunks []Chunk
	var path []string // path[level-1] = last heading at that depth
	var buf strings.Builder

	flush := func() {
		text := strings.TrimSpace(buf.String())
		buf.Reset()
		crumb := strings.Join(path, " > ")
		for _, part := range splitSection(text) {
			chunks = append(chunks, Chunk{HeadingPath: crumb, Text: part, EstTokens: estTokens(part)})
		}
	}

	inFence := false
	for line := range linesOf(md) {
		switch {
		case isFenceLine(line):
			inFence = !inFence
		case !inFence:
			if m := mdHeadingRe.FindStringSubmatch(line); m != nil {
				flush()
				path = pushHeading(path, len(m[1]), m[2])
			}
		}
		writeLine(&buf, line)
	}
	flush()
	return chunks
}

// pushHeading records a heading at its depth, dropping deeper siblings;
// skipped levels (h1 → h3) keep an empty slot so depth stays truthful.
func pushHeading(path []string, level int, title string) []string {
	path = path[:min(len(path), level-1)]
	for len(path) < level-1 {
		path = append(path, "")
	}
	return append(path, title)
}

// splitSection cuts text into pieces of at most chunkMaxChars, preferring
// the coarsest natural boundary that leaves a reasonably full piece:
// paragraph break, then line break, then sentence end, then a space; only
// a single unbroken run falls back to a rune-safe hard cut.
func splitSection(text string) []string {
	var parts []string
	for len(text) > chunkMaxChars {
		cut := boundaryBefore(text, chunkMaxChars)
		parts = append(parts, strings.TrimSpace(text[:cut]))
		text = strings.TrimSpace(text[cut:])
	}
	if text != "" {
		parts = append(parts, text)
	}
	return parts
}

var sentenceEnds = []string{". ", "! ", "? ", "。", "！", "？"}

// boundaryBefore returns the cut offset (<= limit, UTF-8 safe) after the
// best boundary found in the back half of text[:limit].
func boundaryBefore(text string, limit int) int {
	limit = runeFloor(text, limit)
	window, floor := text[:limit], limit/2
	for _, sep := range []string{"\n\n", "\n"} {
		if i := strings.LastIndex(window, sep); i >= floor {
			return i + len(sep)
		}
	}
	best := -1
	for _, sep := range sentenceEnds {
		if i := strings.LastIndex(window, sep); i >= 0 {
			best = max(best, i+len(sep))
		}
	}
	if best >= floor {
		return best
	}
	if i := strings.LastIndexByte(window, ' '); i >= floor {
		return i + 1
	}
	return limit
}
