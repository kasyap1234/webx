package fulfill

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasyap1234/webx/internal/license"
)

func signStd(secret, id, ts string, body []byte) string {
	key := []byte(secret)
	if strings.HasPrefix(secret, "whsec_") {
		if b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_")); err == nil {
			key = b
		}
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "." + string(body)))
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func signStripe(secret, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "." + string(body)))
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyPolar(t *testing.T) {
	body := []byte(`{"type":"order.paid","data":{}}`)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	cases := []struct {
		name    string
		secret  string
		wantErr bool
	}{
		{"plain secret", "mysecret", false},
		{"whsec_ base64", "whsec_" + base64.StdEncoding.EncodeToString([]byte("k3y-bytes")), false},
		{"empty secret", "", true},
	}
	for _, tc := range cases {
		sig := signStd(tc.secret, "msg_1", ts, body)
		err := VerifyPolar(tc.secret, "msg_1", ts, sig, body)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err=%v wantErr=%v", tc.name, err, tc.wantErr)
		}
	}
	// tampered body fails
	sig := signStd("s", "m", ts, body)
	if err := VerifyPolar("s", "m", ts, sig, []byte(`{"tampered":1}`)); err == nil {
		t.Error("tampered body verified")
	}
	// stale timestamp fails
	old := strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)
	sig = signStd("s", "m", old, body)
	if err := VerifyPolar("s", "m", old, sig, body); err == nil {
		t.Error("stale timestamp verified")
	}
}

func TestVerifyStripe(t *testing.T) {
	body := []byte(`{"type":"checkout.session.completed"}`)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	hdr := signStripe("whsec_test", ts, body)
	if err := VerifyStripe("whsec_test", hdr, body); err != nil {
		t.Fatalf("valid stripe sig rejected: %v", err)
	}
	if err := VerifyStripe("whsec_wrong", hdr, body); err == nil {
		t.Error("wrong secret verified")
	}
	if err := VerifyStripe("whsec_test", hdr, []byte(`{}`)); err == nil {
		t.Error("tampered body verified")
	}
}

func TestPolarOrderParse(t *testing.T) {
	body := []byte(`{"type":"order.paid","id":"evt_1","data":{"id":"ord_1","product_id":"prod_pro","customer":{"email":"a@b.c"}}}`)
	o, err := PolarOrder(body)
	if err != nil || o == nil {
		t.Fatalf("order.paid not extracted: %v", err)
	}
	if o.Email != "a@b.c" || o.ProductID != "prod_pro" || o.EventID != "polar:order:ord_1" {
		t.Errorf("bad order: %+v", o)
	}
	// unrelated event → nil (ack'd but not fulfilled)
	o, err = PolarOrder([]byte(`{"type":"subscription.updated","data":{}}`))
	if o != nil || err != nil {
		t.Errorf("non-paid event should be nil, got %+v", o)
	}
}

func TestStripeSessionParse(t *testing.T) {
	mk := func(typ, status string) []byte {
		return []byte(`{"id":"evt_9","type":"` + typ + `","data":{"object":{"id":"cs_1","payment_status":"` + status + `","customer_details":{"email":"x@y.z"},"metadata":{"tier":"enterprise"}}}}`)
	}
	o, sid, err := StripeSession(mk("checkout.session.completed", "paid"))
	if err != nil || o == nil {
		t.Fatalf("paid session not extracted: %v", err)
	}
	if o.Tier != "enterprise" || o.Email != "x@y.z" || sid != "cs_1" || o.EventID != "stripe:session:cs_1" {
		t.Errorf("bad session: %+v sid=%s", o, sid)
	}
	if o, _, _ := StripeSession(mk("checkout.session.completed", "unpaid")); o != nil {
		t.Error("unpaid completed session must not produce an order")
	}
	// async success for the same session shares the idempotency key
	a, _, _ := StripeSession(mk("checkout.session.async_payment_succeeded", "paid"))
	if a == nil || a.EventID != "stripe:session:cs_1" {
		t.Errorf("async success: %+v", a)
	}
	if o, _, _ := StripeSession(mk("checkout.session.async_payment_failed", "unpaid")); o != nil {
		t.Error("async failure must not produce an order")
	}
}

func TestStripeInvoiceParse(t *testing.T) {
	body := []byte(`{"id":"evt_i","type":"invoice.payment_succeeded","data":{"object":{"id":"in_1","billing_reason":"subscription_cycle","customer_email":"x@y.z","lines":{"data":[{"price":{"id":"price_pro"}}]}}}}`)
	o, err := StripeInvoice(body)
	if err != nil || o == nil {
		t.Fatalf("invoice not extracted: %v", err)
	}
	if o.ProductID != "price_pro" || o.Email != "x@y.z" || o.EventID != "stripe:invoice:in_1" {
		t.Errorf("bad invoice order: %+v", o)
	}
	first := []byte(strings.Replace(string(body), "subscription_cycle", "subscription_create", 1))
	if o, _ := StripeInvoice(first); o != nil {
		t.Error("subscription_create invoice is fulfilled by the session event")
	}
}

func TestParseProductMap(t *testing.T) {
	m := ParseProductMap(" a:pro , b:enterprise:400 ,c:pro:90")
	if m["a"].Tier != "pro" || m["a"].Days != 35 {
		t.Errorf("default days for pro: %+v", m["a"])
	}
	if m["b"].Tier != "enterprise" || m["b"].Days != 400 {
		t.Errorf("explicit days: %+v", m["b"])
	}
	if m["c"].Days != 90 {
		t.Errorf("custom days: %+v", m["c"])
	}
}

func newCfg(t *testing.T, products string) *Config {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "m.pem")
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	if err := os.WriteFile(key, priv, 0o600); err != nil {
		t.Fatal(err)
	}
	return &Config{
		SigningKeyPath: key,
		MailboxDir:     filepath.Join(dir, "mbox"),
		Products:       ParseProductMap(products),
	}
}

func licenseFiles(t *testing.T, cfg *Config) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(cfg.MailboxDir, "*.json"))
	return m
}

func TestFulfillMailboxAndDedup(t *testing.T) {
	cfg := newCfg(t, "prod_pro:pro")
	priv, _ := os.ReadFile(cfg.SigningKeyPath)
	o := &Order{EventID: "polar:e1", Email: "buyer@x.io", ProductID: "prod_pro"}
	id, err := cfg.Fulfill(o)
	if err != nil || id == "" || id == DupID {
		t.Fatalf("fulfill: %v id=%q", err, id)
	}
	files := licenseFiles(t, cfg)
	if len(files) != 1 {
		t.Fatalf("expected 1 license file, got %d", len(files))
	}
	raw, _ := os.ReadFile(files[0])
	prev := license.SetPublicKey(ed25519.PrivateKey(priv).Public().(ed25519.PublicKey))
	t.Cleanup(func() { license.SetPublicKey(prev) })
	l, err := license.Parse(raw)
	if err != nil || l.Tier != "pro" {
		t.Fatalf("minted license invalid: %v", err)
	}
	if id2, _ := cfg.Fulfill(o); id2 != DupID {
		t.Errorf("expected dup, got %q", id2)
	}
	if n := len(licenseFiles(t, cfg)); n != 1 {
		t.Errorf("dedup failed: %d files", n)
	}
}

func TestFulfillRejectsUnmapped(t *testing.T) {
	cfg := newCfg(t, "prod_pro:pro")
	for _, o := range []*Order{
		{EventID: "e1", Email: "a@b.c", ProductID: "prod_unknown"},
		{EventID: "e2", Email: "a@b.c"},
		{EventID: "e3", Email: "a@b.c", Tier: "godmode"},
	} {
		if _, err := cfg.Fulfill(o); !errors.Is(err, ErrUnmappedProduct) {
			t.Errorf("%+v: want ErrUnmappedProduct, got %v", o, err)
		}
	}
	if n := len(licenseFiles(t, cfg)); n != 0 {
		t.Errorf("rejected orders issued %d licenses", n)
	}
	// metadata tier override with a valid tier is allowed
	if _, err := cfg.Fulfill(&Order{EventID: "e4", Email: "a@b.c", Tier: "enterprise"}); err != nil {
		t.Errorf("valid tier override rejected: %v", err)
	}
}

func TestFulfillConcurrentSingleLicense(t *testing.T) {
	cfg := newCfg(t, "prod_pro:pro")
	o := &Order{EventID: "stripe:session:cs_race", Email: "r@x.io", ProductID: "prod_pro"}
	var wg sync.WaitGroup
	var issued atomic.Int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if id, err := cfg.Fulfill(o); err == nil && id != DupID {
				issued.Add(1)
			}
		}()
	}
	wg.Wait()
	if issued.Load() != 1 || len(licenseFiles(t, cfg)) != 1 {
		t.Errorf("issued=%d files=%d, want exactly 1", issued.Load(), len(licenseFiles(t, cfg)))
	}
}

func TestFulfillReleasesClaimOnDeliveryFailure(t *testing.T) {
	cfg := newCfg(t, "prod_pro:pro")
	cfg.ResendKey, cfg.From = "re_test", "x <x@y.z>"
	cfg.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 500, Status: "500", Body: io.NopCloser(strings.NewReader("boom"))}, nil
	})}
	o := &Order{EventID: "polar:retry", Email: "a@b.c", ProductID: "prod_pro"}
	if _, err := cfg.Fulfill(o); err == nil {
		t.Fatal("expected delivery error")
	}
	cfg.ResendKey = "" // fall back to mailbox; the retry must not be treated as dup
	if id, err := cfg.Fulfill(o); err != nil || id == DupID {
		t.Errorf("retry after failure: id=%q err=%v", id, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStripeOrderResolvesPrice(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk_test" {
			http.Error(w, "auth", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"data":[{"price":{"id":"price_pro"}}]}`)
	}))
	defer srv.Close()
	cfg := newCfg(t, "price_pro:pro")
	cfg.StripeAPIKey, cfg.StripeBaseURL = "sk_test", srv.URL
	body := []byte(`{"type":"checkout.session.completed","data":{"object":{"id":"cs_1","payment_status":"paid","customer_details":{"email":"x@y.z"}}}}`)
	o, err := cfg.StripeOrder(body)
	if err != nil || o == nil || o.ProductID != "price_pro" {
		t.Fatalf("order=%+v err=%v", o, err)
	}
	if _, err := cfg.Fulfill(o); err != nil {
		t.Fatal(err)
	}
	unpaid := []byte(strings.Replace(string(body), `"paid"`, `"unpaid"`, 1))
	if o, err := cfg.StripeOrder(unpaid); o != nil || err != nil {
		t.Errorf("unpaid: order=%+v err=%v", o, err)
	}
}
