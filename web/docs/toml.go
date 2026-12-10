package docs

// toml.go — a deliberately small TOML reader covering what dependency
// manifests use: tables, arrays of tables, dotted keys, strings (basic,
// literal, multi-line), arrays, inline tables, and scalars (kept as raw
// text). It is not a validator: malformed input yields an error or a
// best-effort tree, never a panic.

import (
	"fmt"
	"strconv"
	"strings"
)

type tomlTable = map[string]any

// parseTOML decodes src into nested map[string]any / []any / string values.
// Non-string scalars (numbers, bools, dates) are returned as their raw text.
func parseTOML(src string) (tomlTable, error) {
	p := &tomlParser{s: src}
	root := tomlTable{}
	cur := root
	for {
		p.skipBlank()
		if p.eof() {
			return root, nil
		}
		if p.peek() == '[' {
			t, err := p.header(root)
			if err != nil {
				return nil, err
			}
			cur = t
			continue
		}
		if err := p.keyValue(cur); err != nil {
			return nil, err
		}
	}
}

type tomlParser struct {
	s   string
	pos int
}

func (p *tomlParser) eof() bool  { return p.pos >= len(p.s) }
func (p *tomlParser) peek() byte { return p.s[p.pos] }
func (p *tomlParser) errf(f string, a ...any) error {
	line := 1 + strings.Count(p.s[:min(p.pos, len(p.s))], "\n")
	return fmt.Errorf("toml line %d: %s", line, fmt.Sprintf(f, a...))
}

// skipBlank skips whitespace, newlines and comments.
func (p *tomlParser) skipBlank() {
	for !p.eof() {
		switch c := p.peek(); {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			p.pos++
		case c == '#':
			p.skipLine()
		default:
			return
		}
	}
}

func (p *tomlParser) skipSpace() {
	for !p.eof() && (p.peek() == ' ' || p.peek() == '\t') {
		p.pos++
	}
}

func (p *tomlParser) skipLine() {
	for !p.eof() && p.peek() != '\n' {
		p.pos++
	}
}

// header parses [a.b] or [[a.b]] and returns the table to fill.
func (p *tomlParser) header(root tomlTable) (tomlTable, error) {
	array := strings.HasPrefix(p.s[p.pos:], "[[")
	p.pos++
	if array {
		p.pos++
	}
	keys, err := p.keyPath()
	if err != nil {
		return nil, err
	}
	closer := "]"
	if array {
		closer = "]]"
	}
	if !strings.HasPrefix(p.s[p.pos:], closer) {
		return nil, p.errf("unterminated table header")
	}
	p.pos += len(closer)
	p.skipSpace()
	if !p.eof() && p.peek() == '#' {
		p.skipLine()
	}
	return descend(root, keys, array)
}

// descend walks (creating) the path; for arrays it appends a fresh table.
func descend(t tomlTable, keys []string, array bool) (tomlTable, error) {
	for i, k := range keys {
		last := i == len(keys)-1
		switch v := t[k].(type) {
		case nil:
			if last && array {
				n := tomlTable{}
				t[k] = []any{n}
				return n, nil
			}
			n := tomlTable{}
			t[k] = n
			t = n
		case tomlTable:
			t = v
		case []any:
			if last && array {
				n := tomlTable{}
				t[k] = append(v, n)
				return n, nil
			}
			if len(v) == 0 {
				return nil, fmt.Errorf("toml: empty array of tables %q", k)
			}
			tt, ok := v[len(v)-1].(tomlTable)
			if !ok {
				return nil, fmt.Errorf("toml: %q is not a table", k)
			}
			t = tt
		default:
			return nil, fmt.Errorf("toml: key %q redefined", k)
		}
	}
	return t, nil
}

// keyPath parses a dotted key: bare or quoted parts separated by dots.
func (p *tomlParser) keyPath() ([]string, error) {
	var keys []string
	for {
		p.skipSpace()
		if p.eof() {
			return nil, p.errf("unexpected end in key")
		}
		var k string
		switch c := p.peek(); c {
		case '"', '\'':
			s, err := p.str()
			if err != nil {
				return nil, err
			}
			k = s
		default:
			start := p.pos
			for !p.eof() && isBareKey(p.peek()) {
				p.pos++
			}
			if p.pos == start {
				return nil, p.errf("invalid key character %q", c)
			}
			k = p.s[start:p.pos]
		}
		keys = append(keys, k)
		p.skipSpace()
		if p.eof() || p.peek() != '.' {
			return keys, nil
		}
		p.pos++
	}
}

func isBareKey(c byte) bool {
	return c == '-' || c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func (p *tomlParser) keyValue(into tomlTable) error {
	keys, err := p.keyPath()
	if err != nil {
		return err
	}
	p.skipSpace()
	if p.eof() || p.peek() != '=' {
		return p.errf("expected '=' after key %q", strings.Join(keys, "."))
	}
	p.pos++
	val, err := p.value()
	if err != nil {
		return err
	}
	parent, err := descend(into, keys[:len(keys)-1], false)
	if err != nil {
		return err
	}
	parent[keys[len(keys)-1]] = val
	p.skipSpace()
	if !p.eof() && p.peek() == '#' {
		p.skipLine()
	}
	return nil
}

func (p *tomlParser) value() (any, error) {
	p.skipSpace()
	if p.eof() {
		return nil, p.errf("missing value")
	}
	switch p.peek() {
	case '"', '\'':
		return p.str()
	case '[':
		return p.array()
	case '{':
		return p.inlineTable()
	}
	start := p.pos
	for !p.eof() {
		c := p.peek()
		if c == ',' || c == ']' || c == '}' || c == '\n' || c == '#' || c == '\r' {
			break
		}
		p.pos++
	}
	return strings.TrimSpace(p.s[start:p.pos]), nil
}

func (p *tomlParser) array() ([]any, error) {
	p.pos++ // [
	out := []any{}
	for {
		p.skipBlank()
		if p.eof() {
			return nil, p.errf("unterminated array")
		}
		if p.peek() == ']' {
			p.pos++
			return out, nil
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		p.skipBlank()
		if !p.eof() && p.peek() == ',' {
			p.pos++
		}
	}
}

func (p *tomlParser) inlineTable() (tomlTable, error) {
	p.pos++ // {
	t := tomlTable{}
	for {
		p.skipBlank()
		if p.eof() {
			return nil, p.errf("unterminated inline table")
		}
		if p.peek() == '}' {
			p.pos++
			return t, nil
		}
		if err := p.keyValue(t); err != nil {
			return nil, err
		}
		p.skipBlank()
		if !p.eof() && p.peek() == ',' {
			p.pos++
		}
	}
}

// str parses basic ("…"), literal ('…') and their triple-quoted forms.
func (p *tomlParser) str() (string, error) {
	q := p.peek()
	triple := strings.Repeat(string(q), 3)
	multi := strings.HasPrefix(p.s[p.pos:], triple)
	if multi {
		p.pos += 3
		if strings.HasPrefix(p.s[p.pos:], "\r\n") {
			p.pos += 2
		} else if !p.eof() && p.peek() == '\n' {
			p.pos++
		}
	} else {
		p.pos++
	}
	var b strings.Builder
	for !p.eof() {
		c := p.peek()
		switch {
		case multi && strings.HasPrefix(p.s[p.pos:], triple):
			p.pos += 3
			return b.String(), nil
		case !multi && c == q:
			p.pos++
			return b.String(), nil
		case !multi && c == '\n':
			return "", p.errf("newline in string")
		case q == '"' && c == '\\':
			if err := p.escape(&b); err != nil {
				return "", err
			}
		default:
			b.WriteByte(c)
			p.pos++
		}
	}
	return "", p.errf("unterminated string")
}

func (p *tomlParser) escape(b *strings.Builder) error {
	p.pos++ // backslash
	if p.eof() {
		return p.errf("dangling escape")
	}
	c := p.peek()
	p.pos++
	switch c {
	case 'n':
		b.WriteByte('\n')
	case 't':
		b.WriteByte('\t')
	case 'r':
		b.WriteByte('\r')
	case 'b':
		b.WriteByte('\b')
	case 'f':
		b.WriteByte('\f')
	case 'u', 'U':
		n := 4
		if c == 'U' {
			n = 8
		}
		if p.pos+n > len(p.s) {
			return p.errf("short unicode escape")
		}
		r, err := strconv.ParseUint(p.s[p.pos:p.pos+n], 16, 32)
		if err != nil {
			return p.errf("bad unicode escape")
		}
		b.WriteRune(rune(r))
		p.pos += n
	case '\n', ' ', '\t', '\r': // line-ending backslash: trim following whitespace
		for !p.eof() && strings.ContainsRune(" \t\r\n", rune(p.peek())) {
			p.pos++
		}
	default: // \" \\ and unknown escapes pass the character through
		b.WriteByte(c)
	}
	return nil
}

// tomlGet walks nested tables by key; the second result reports presence.
func tomlGet(t tomlTable, keys ...string) (any, bool) {
	var cur any = t
	for _, k := range keys {
		m, ok := cur.(tomlTable)
		if !ok {
			return nil, false
		}
		if cur, ok = m[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func tomlTableAt(t tomlTable, keys ...string) tomlTable {
	v, _ := tomlGet(t, keys...)
	m, _ := v.(tomlTable)
	return m
}

func tomlStrings(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
