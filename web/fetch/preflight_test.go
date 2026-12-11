package fetch

import (
	"context"
	"testing"

	"github.com/kasyap1234/webx/web/netguard"
)

// The session-only render path must run the same proxy/URL gate as prepare.
func TestSessionRenderRunsPreflight(t *testing.T) {
	pol := &netguard.Policy{BlockPrivate: true}
	_, err := Fetch(context.Background(), FetchRequest{
		PageSession: "s1", Render: true, Policy: pol, Proxy: "http://not-allowlisted.invalid:8080",
	})
	if got := ErrorCode(err); got != CodeBlockedByPolicy {
		t.Fatalf("code = %q (err %v), want %q", got, err, CodeBlockedByPolicy)
	}
}
