package render

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod"
)

// A session closed while its tab is still being created must not adopt (and
// leak) the tab that arrives afterwards.
func TestSessionClosedMidCreationDiscardsTab(t *testing.T) {
	var discarded atomic.Int32
	old := discardPage
	discardPage = func(*rod.Page) { discarded.Add(1) }
	defer func() { discardPage = old }()

	st := newSessionStore(4, time.Minute)
	key := sessionKey{name: "racy"}
	_, _, err := st.open(context.Background(), key, nil, func(context.Context) (*rod.Page, error) {
		st.closeByName("racy") // lands while newPage is in flight
		return &rod.Page{}, nil
	})
	if !errors.Is(err, errSessionClosed) {
		t.Fatalf("err = %v, want errSessionClosed", err)
	}
	if discarded.Load() != 1 {
		t.Fatalf("late tab discarded %d times, want 1", discarded.Load())
	}
	if len(st.m) != 0 {
		t.Fatal("dead session still in the store")
	}
}
