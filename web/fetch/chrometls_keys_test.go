package fetch

import (
	"net"
	"net/url"
	"testing"
	"time"
)

func TestCanonicalAddrIsPunycode(t *testing.T) {
	for in, want := range map[string]string{
		"https://bücher.example/":      "xn--bcher-kva.example:443",
		"https://Bücher.example:8443/": "xn--bcher-kva.example:8443",
		"https://example.com/":         "example.com:443",
		"https://[::1]:444/":           "[::1]:444",
	} {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := canonicalAddr(u); got != want {
			t.Errorf("canonicalAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParkedConnsExpire(t *testing.T) {
	tr := &chromeTransport{parked: map[string][]parkedConn{}}
	stale, stalePeer := net.Pipe()
	defer stalePeer.Close()
	fresh, freshPeer := net.Pipe()
	defer freshPeer.Close()
	defer fresh.Close()
	tr.parked["h:443"] = []parkedConn{
		{conn: fresh, at: time.Now()},
		{conn: stale, at: time.Now().Add(-2 * parkedTTL)},
	}
	// The stale conn is on top of the stack; it must be closed and skipped.
	if got := tr.takeParked("h:443"); got != fresh {
		t.Fatalf("takeParked returned %v, want the fresh conn", got)
	}
	if _, err := stale.Write([]byte("x")); err == nil {
		t.Fatal("expired parked conn was not closed")
	}
	if tr.takeParked("h:443") != nil {
		t.Fatal("nothing should remain")
	}
}
