package netguard

import (
	"context"
	"errors"
	"testing"
)

func TestCheckURLNormalizesUnicodeHosts(t *testing.T) {
	p := &Policy{Deny: []string{"evil.com"}}
	for _, u := range []string{
		"http://ｅｖｉｌ.com/",  // full-width letters
		"http://evil。com/",  // ideographic full stop
		"http://evil．com/",  // U+FF0E full-width dot
		"http://ev​il.com/", // zero-width space
		"http://sub.ｅｖｉｌ.com/",
	} {
		if err := p.CheckURL(context.Background(), u); !errors.Is(err, ErrBlocked) {
			t.Errorf("%q: want blocked, got %v", u, err)
		}
	}
	priv := &Policy{BlockPrivate: true, Resolver: &stubResolver{err: errors.New("must not resolve")}}
	for _, u := range []string{"http://１２７．０．０．１/", "http://127．0．0．1/"} {
		if err := priv.CheckURL(context.Background(), u); !errors.Is(err, ErrBlocked) {
			t.Errorf("%q: want blocked, got %v", u, err)
		}
	}
	if err := p.CheckURL(context.Background(), "http://good.com/"); err != nil {
		t.Errorf("good.com: %v", err)
	}
}

func TestAllowNAT64(t *testing.T) {
	ctx := context.Background()
	pub := "http://[64:ff9b::808:808]/"    // 8.8.8.8
	meta := "http://[64:ff9b::a9fe:a9fe]/" // 169.254.169.254
	def := &Policy{BlockPrivate: true}
	if err := def.CheckURL(ctx, pub); !errors.Is(err, ErrBlocked) {
		t.Errorf("default must block NAT64: %v", err)
	}
	on := &Policy{BlockPrivate: true, AllowNAT64: true}
	if err := on.CheckURL(ctx, pub); err != nil {
		t.Errorf("AllowNAT64 public: %v", err)
	}
	if err := on.CheckURL(ctx, meta); !errors.Is(err, ErrBlocked) {
		t.Errorf("AllowNAT64 must still block embedded metadata: %v", err)
	}
	if err := on.Control("tcp", "[64:ff9b::808:808]:80", nil); err != nil {
		t.Errorf("Control AllowNAT64: %v", err)
	}
	if err := def.Control("tcp", "[64:ff9b::808:808]:80", nil); err == nil {
		t.Error("Control default should block NAT64")
	}
}
