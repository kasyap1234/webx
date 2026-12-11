package fetch

import (
	"net/url"
	"testing"
)

// RFC 9309 §2.2.2: pattern and target are compared in one percent-encoded form.
func TestRobotsPercentEncodingCanonicalization(t *testing.T) {
	for _, c := range []struct {
		disallow string
		blocked  []string
		allowed  []string
	}{
		{"/ü", []string{"/ü", "/%C3%BC", "/%c3%bc"}, []string{"/u"}},
		{"/a%2fb", []string{"/a%2fb", "/a%2Fb"}, []string{"/a/b"}},
		{"/caf%c3%a9", []string{"/café", "/caf%C3%A9", "/caf%c3%a9"}, []string{"/cafe"}},
		{"/%7Euser", []string{"/~user"}, nil},
	} {
		rf := parseRobots([]byte("User-agent: *\nDisallow: " + c.disallow + "\n"))
		for _, p := range c.blocked {
			u, err := url.Parse("https://example.com" + p)
			if err != nil {
				t.Fatal(err)
			}
			if rf.allowed(robotsAgent, robotsTarget(u)) {
				t.Errorf("Disallow %q should block %q", c.disallow, p)
			}
		}
		for _, p := range c.allowed {
			u, _ := url.Parse("https://example.com" + p)
			if !rf.allowed(robotsAgent, robotsTarget(u)) {
				t.Errorf("Disallow %q should allow %q", c.disallow, p)
			}
		}
	}
}
