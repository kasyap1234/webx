package fetch

import (
	"context"
	"testing"

	"github.com/kasyap1234/webx/web/netguard"
)

// Extract's own fetch honours Policy: the metadata address is refused
// before any connection is made (and before any LLM call).
func TestExtractFetchIsGuarded(t *testing.T) {
	_, err := Extract(context.Background(), ExtractRequest{
		URL:    "http://169.254.169.254/latest/meta-data/",
		Policy: &netguard.Policy{BlockPrivate: true},
	})
	if err == nil {
		t.Fatal("extract must refuse a policy-blocked target")
	}
}
