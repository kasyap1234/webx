package mcp

import (
	"context"
	"testing"
)

// Regression: a second in-flight request reusing an id must be refused, not
// overwrite the first one's cancel registration.
func TestBeginRejectsDuplicateInflightID(t *testing.T) {
	ss := newSession(v20250618, true)
	id := []byte(`7`)
	_, inf, done, ok := ss.begin(context.Background(), id)
	if !ok {
		t.Fatal("first begin refused")
	}
	if _, _, _, ok := ss.begin(context.Background(), id); ok {
		t.Fatal("duplicate in-flight id accepted")
	}
	if ss.inflight["7"] != inf {
		t.Fatal("first registration was overwritten")
	}
	done()
	if _, _, done2, ok := ss.begin(context.Background(), id); !ok {
		t.Fatal("id not reusable after completion")
	} else {
		done2()
	}
}
