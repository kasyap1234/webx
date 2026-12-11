package fetch

import (
	"strings"
	"testing"
)

const scopePage = `<html><body>
<nav><a href="/x">NAVJUNK</a></nav>
<article><h1>Real Content</h1><p>the good part</p></article>
<footer>FOOTJUNK</footer>
</body></html>`

// applySelectors scopes an HTML body and serializes the result.
func applySelectors(body []byte, include, exclude []string) ([]byte, error) {
	p, err := parsePage(body)
	if err != nil {
		return nil, err
	}
	scoped, err := p.scope(include, exclude)
	if err != nil {
		return nil, err
	}
	return []byte(scoped.htmlString()), nil
}

func TestScopeIncludeThenExclude(t *testing.T) {
	out, err := applySelectors([]byte(scopePage), []string{"body"}, []string{"nav", "footer"})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(out); strings.Contains(s, "NAVJUNK") || !strings.Contains(s, "Real Content") {
		t.Fatalf("exclude must apply on top of include: %s", s)
	}
}

func TestScopeInclude(t *testing.T) {
	out, err := applySelectors([]byte(scopePage), []string{"article"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "Real Content") {
		t.Fatalf("include lost the article: %s", s)
	}
	if strings.Contains(s, "NAVJUNK") || strings.Contains(s, "FOOTJUNK") {
		t.Fatalf("include kept surrounding boilerplate: %s", s)
	}
}

func TestScopeExclude(t *testing.T) {
	out, err := applySelectors([]byte(scopePage), nil, []string{"nav", "footer"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Contains(s, "NAVJUNK") || strings.Contains(s, "FOOTJUNK") {
		t.Fatalf("exclude kept boilerplate: %s", s)
	}
	if !strings.Contains(s, "Real Content") {
		t.Fatalf("exclude dropped content: %s", s)
	}
}

func TestScopeIncludeMiss(t *testing.T) {
	_, err := applySelectors([]byte(scopePage), []string{".nope"}, nil)
	if err == nil {
		t.Fatal("include matching nothing should error, not silently return empty")
	}
}
