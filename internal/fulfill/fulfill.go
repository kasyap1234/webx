// Package fulfill turns payment-provider webhooks into signed webx license
// files and delivers them to customers. It's the maintainer-side half of the
// purchase flow: a checkout link (Polar.sh or Stripe) → webhook → signed
// license → email. The customer's webx binary already knows how to verify the
// signature; this package just automates `webx license gen` + delivery.
//
// Standard library only — the service runs unattended next to the maintainer
// key, so the dependency surface stays deliberately thin.
package fulfill

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kasyap1234/webx/internal/license"
	"github.com/kasyap1234/webx/internal/store"
)

// sigTolerance is the Standard-Webhooks/Stripe timestamp window.
const sigTolerance = 5 * time.Minute

// Config is sourced from env in cmd/webxl.
type Config struct {
	// SigningKeyPath — maintainer ed25519 private key (WEBX_MAINTAINER_KEY).
	SigningKeyPath string
	// PolarSecret — webhook secret (POLAR_WEBHOOK_SECRET; Standard Webhooks,
	// optional whsec_-style prefix handled).
	PolarSecret string
	// StripeSecret — webhook endpoint secret (STRIPE_WEBHOOK_SECRET, whsec_…).
	StripeSecret string
	// StripeAPIKey — sk_… for fetching checkout line items (STRIPE_SECRET_KEY).
	StripeAPIKey string
	// ResendKey — email delivery (RESEND_API_KEY). Empty → mailbox files.
	ResendKey string
	// From — RFC-822 sender (LICENSE_FROM, e.g. "webx licenses <licenses@x.dev>").
	From string
	// MailboxDir — fallback spool: license + a .txt note per order for manual
	// sending when Resend isn't configured (default ~/.webx/mailbox).
	MailboxDir string
	// Products maps provider product/price id → tier+validity
	// (POLAR_TIERS / STRIPE_TIERS, e.g. "prod_abc:pro:35,prod_xyz:enterprise:400").
	Products map[string]ProductRule
	// HTTPClient is injectable for tests.
	HTTPClient *http.Client
	// StripeBaseURL overrides https://api.stripe.com (tests).
	StripeBaseURL string
}

// ProductRule binds a provider product/price id to a license tier + validity.
type ProductRule struct {
	Tier string
	Days int
}

// ParseProductMap parses "id:tier[:days],id2:tier" — missing days →
// per-tier default (pro 35 ≈ monthly renewal buffer, enterprise 400 ≈ annual).
func ParseProductMap(s string) map[string]ProductRule {
	m := map[string]ProductRule{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		f := strings.SplitN(part, ":", 3)
		if len(f) < 2 {
			continue
		}
		r := ProductRule{Tier: f[1]}
		if len(f) == 3 {
			r.Days, _ = strconv.Atoi(f[2])
		}
		if r.Days == 0 {
			r.Days = map[string]int{license.TierPro: 35, license.TierEnterprise: 400}[r.Tier]
		}
		m[f[0]] = r
	}
	return m
}

// ── Signature verification ──────────────────────────────────────────────

// VerifyPolar checks a Standard Webhooks delivery (webhook-id,
// webhook-timestamp, webhook-signature; HMAC-SHA256 base64 over
// "{id}.{ts}.{body}").
func VerifyPolar(secret, id, ts, sigHeader string, body []byte) error {
	if secret == "" {
		return errors.New("polar webhook secret not configured")
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(t, 0)) > sigTolerance || time.Until(time.Unix(t, 0)) > sigTolerance {
		return errors.New("webhook timestamp outside tolerance")
	}
	key := []byte(secret)
	if i := strings.LastIndex(secret, "_"); strings.HasPrefix(secret, "whsec_") {
		// Standard Webhooks generated secrets: whsec_ + base64 key material.
		if b, derr := base64.StdEncoding.DecodeString(secret[i+1:]); derr == nil {
			key = b
		}
	}
	signed := id + "." + ts + "." + string(body)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signed))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	for _, entry := range strings.Fields(sigHeader) {
		ver, sig, ok := strings.Cut(entry, ",")
		if ok && ver == "v1" && hmac.Equal([]byte(sig), []byte(want)) {
			return nil
		}
	}
	return errors.New("webhook signature mismatch")
}

// VerifyStripe checks Stripe-Signature: "t=…,v1=hex,…" HMAC-SHA256 hex over
// "{t}.{body}" keyed by the endpoint secret (used raw, whsec_ prefix included).
func VerifyStripe(secret, header string, body []byte) error {
	if secret == "" {
		return errors.New("stripe webhook secret not configured")
	}
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(t, 0)) > sigTolerance || time.Until(time.Unix(t, 0)) > sigTolerance {
		return errors.New("webhook timestamp outside tolerance")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "." + string(body)))
	want := hex.EncodeToString(mac.Sum(nil))
	for _, s := range sigs {
		if hmac.Equal([]byte(s), []byte(want)) {
			return nil
		}
	}
	return errors.New("webhook signature mismatch")
}

// ── Order extraction ────────────────────────────────────────────────────

// Order is the normalized "someone paid" fact both providers reduce to.
type Order struct {
	// EventID is the idempotency key. It identifies the *payment*, not the
	// webhook delivery, so Stripe's completed + async_payment_succeeded events
	// for one session collapse into a single license.
	EventID   string
	Email     string
	ProductID string // polar product id / stripe price id — tier mapping key
	Tier      string // explicit tier override (session metadata); must be a known tier
}

// PolarOrder parses an order.paid event (covers first purchase AND each
// subscription renewal — Polar emits an order per billing cycle).
func PolarOrder(body []byte) (*Order, error) {
	var ev struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Data struct {
			ID        string `json:"id"`
			Status    string `json:"status"`
			ProductID string `json:"product_id"`
			Product   struct {
				ID string `json:"id"`
			} `json:"product"`
			Customer struct {
				Email string `json:"email"`
			} `json:"customer"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, err
	}
	if ev.Type != "order.paid" {
		return nil, nil // subscribed event we don't act on
	}
	if ev.Data.Status != "" && ev.Data.Status != "paid" {
		return nil, nil
	}
	return &Order{
		EventID:   "polar:order:" + first(ev.Data.ID, ev.ID),
		Email:     ev.Data.Customer.Email,
		ProductID: first(ev.Data.ProductID, ev.Data.Product.ID),
	}, nil
}

// StripeSession parses checkout.session.completed and
// checkout.session.async_payment_succeeded. A completed session whose
// payment_status isn't "paid" (delayed methods such as bank debits) is not an
// order yet — Stripe sends async_payment_succeeded once funds settle.
// Returns the session id so callers can resolve the price.
func StripeSession(body []byte) (*Order, string, error) {
	var ev struct {
		Type string `json:"type"`
		Data struct {
			Object struct {
				ID             string `json:"id"`
				PaymentStatus  string `json:"payment_status"`
				CustomerEmail  string `json:"customer_email"`
				CustomerDetail struct {
					Email string `json:"email"`
				} `json:"customer_details"`
				Metadata map[string]string `json:"metadata"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, "", err
	}
	switch ev.Type {
	case "checkout.session.completed":
		if ev.Data.Object.PaymentStatus != "paid" {
			return nil, "", nil
		}
	case "checkout.session.async_payment_succeeded":
	default:
		return nil, "", nil
	}
	obj := ev.Data.Object
	return &Order{
		EventID: "stripe:session:" + obj.ID,
		Email:   first(obj.CustomerDetail.Email, obj.CustomerEmail),
		Tier:    obj.Metadata["tier"],
	}, obj.ID, nil
}

// StripeInvoice extracts a renewal order from invoice.payment_succeeded —
// invoice line items carry price ids inline (no expansion call needed).
// The first invoice of a subscription (billing_reason=subscription_create) is
// skipped: the checkout session event already fulfilled it.
func StripeInvoice(body []byte) (*Order, error) {
	var ev struct {
		Type string `json:"type"`
		Data struct {
			Object struct {
				ID            string `json:"id"`
				Status        string `json:"status"`
				BillingReason string `json:"billing_reason"`
				CustomerEmail string `json:"customer_email"`
				Lines         struct {
					Data []struct {
						Price struct {
							ID string `json:"id"`
						} `json:"price"`
					} `json:"data"`
				} `json:"lines"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, err
	}
	obj := ev.Data.Object
	if ev.Type != "invoice.payment_succeeded" || obj.BillingReason == "subscription_create" ||
		(obj.Status != "" && obj.Status != "paid") {
		return nil, nil
	}
	o := &Order{EventID: "stripe:invoice:" + obj.ID, Email: obj.CustomerEmail}
	for _, l := range obj.Lines.Data {
		if l.Price.ID != "" {
			o.ProductID = l.Price.ID
			break
		}
	}
	return o, nil
}

// StripeOrder routes any Stripe webhook body to an Order, resolving the price
// behind checkout sessions when the payload lacks it. A nil Order means the
// event isn't one we fulfil.
func (c *Config) StripeOrder(body []byte) (*Order, error) {
	if o, err := StripeInvoice(body); err != nil || o != nil {
		return o, err
	}
	o, sessionID, err := StripeSession(body)
	if err != nil || o == nil {
		return o, err
	}
	pid, err := c.StripeSessionPrice(sessionID)
	if err != nil {
		return nil, fmt.Errorf("stripe line items: %w", err) // transient → caller 5xx → Stripe retries
	}
	o.ProductID = pid
	return o, nil
}

// StripeSessionPrice fetches the price behind a checkout session when the
// webhook payload doesn't carry it — one authenticated call, only when
// STRIPE_SECRET_KEY is configured.
func (c *Config) StripeSessionPrice(sessionID string) (string, error) {
	if c.StripeAPIKey == "" || sessionID == "" {
		return "", nil
	}
	req, err := http.NewRequest(http.MethodGet,
		c.stripeBase()+"/v1/checkout/sessions/"+sessionID+"/line_items?limit=1", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.StripeAPIKey)
	resp, err := c.http().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("status %s", resp.Status)
	}
	var out struct {
		Data []struct {
			Price struct {
				ID string `json:"id"`
			} `json:"price"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if len(out.Data) == 0 {
		return "", nil
	}
	return out.Data[0].Price.ID, nil
}

func (c *Config) stripeBase() string {
	if c.StripeBaseURL != "" {
		return c.StripeBaseURL
	}
	return "https://api.stripe.com"
}

func (c *Config) http() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ── Fulfillment ─────────────────────────────────────────────────────────

// ErrUnmappedProduct means the order's product/price id isn't in the tier map
// (and no valid tier override was supplied). The caller should log it and ack
// the webhook: retrying can't fix a config gap, and guessing a tier would
// hand out paid entitlements.
var ErrUnmappedProduct = errors.New("fulfill: product not mapped to a tier")

// DupID is returned by Fulfill when the order was already (being) fulfilled.
const DupID = "dup"

var tierDays = map[string]int{license.TierPro: 35, license.TierEnterprise: 400}

// resolve picks tier + validity. A metadata tier override must name a known
// tier; otherwise the product map decides. It never defaults.
func (c *Config) resolve(o *Order) (tier string, days int, err error) {
	rule := c.Products[o.ProductID]
	tier = rule.Tier
	if _, ok := tierDays[o.Tier]; ok {
		tier = o.Tier
	}
	if _, ok := tierDays[tier]; !ok {
		return "", 0, fmt.Errorf("%w: %q", ErrUnmappedProduct, o.ProductID)
	}
	days = rule.Days
	if days == 0 || tier != rule.Tier {
		days = tierDays[tier]
	}
	return tier, days, nil
}

// Fulfill mints + delivers a license for a paid order. The idempotency key is
// claimed atomically *before* minting, so concurrent provider retries cannot
// double-email; the claim is released if delivery fails so the retry succeeds.
func (c *Config) Fulfill(o *Order) (string, error) {
	if o == nil || o.Email == "" {
		return "", nil
	}
	tier, days, err := c.resolve(o)
	if err != nil {
		return "", err
	}
	priv, err := os.ReadFile(c.SigningKeyPath)
	if err != nil {
		return "", fmt.Errorf("maintainer key: %w", err)
	}
	seen := c.seen()
	ok, err := seen.claim(o.EventID)
	if err != nil {
		return "", fmt.Errorf("idempotency store: %w", err)
	}
	if !ok {
		return DupID, nil
	}
	id, err := c.mint(priv, o, tier, days)
	if err != nil {
		seen.release(o.EventID)
		return "", err
	}
	return id, nil
}

// mint signs a license and delivers it.
func (c *Config) mint(priv []byte, o *Order, tier string, days int) (string, error) {
	now := time.Now().UTC()
	lic := &license.License{
		ID:      "lic_" + now.Format("20060102") + "_" + store.NewID(),
		Email:   o.Email,
		Tier:    tier,
		Issued:  now.Format(time.RFC3339),
		Expires: now.AddDate(0, 0, days).Format(time.RFC3339),
	}
	if err := license.Sign(priv, lic); err != nil {
		return "", err
	}
	raw, err := json.MarshalIndent(lic, "", "  ")
	if err != nil {
		return "", err
	}
	if err := c.deliver(o.Email, lic, raw); err != nil {
		return "", err
	}
	return lic.ID, nil
}

func (c *Config) mailboxDir() string {
	if c.MailboxDir != "" {
		return c.MailboxDir
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".webx", "mailbox")
}

func (c *Config) seen() *seenSet {
	return &seenSet{path: filepath.Join(c.mailboxDir(), ".fulfill-seen")}
}

// deliver sends the license — Resend when configured, mailbox spool otherwise.
func (c *Config) deliver(email string, lic *license.License, raw []byte) error {
	if c.ResendKey != "" && c.From != "" {
		return c.deliverResend(email, lic, raw)
	}
	dir := c.mailboxDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	safe := strings.NewReplacer("@", "_at_", "/", "_", "\\", "_").Replace(email)
	base := filepath.Join(dir, fmt.Sprintf("%s-%s", safe, lic.ID))
	if err := os.WriteFile(base+".json", raw, 0o600); err != nil {
		return err
	}
	note := fmt.Sprintf("License for %s (tier %s, expires %s)\n\nSend %s to the customer.\nThey run: webx license install <file>\n",
		email, lic.Tier, lic.Expires, base+".json")
	return os.WriteFile(base+".txt", []byte(note), 0o600)
}

func (c *Config) deliverResend(email string, lic *license.License, raw []byte) error {
	payload := map[string]any{
		"from":    c.From,
		"to":      []string{email},
		"subject": fmt.Sprintf("Your webx %s license", lic.Tier),
		"html": fmt.Sprintf(`<p>Thanks — your webx <b>%s</b> license is attached.</p>
<p>Install it on your deployment:</p>
<pre>webx license install webx-license.json
# or export WEBX_LICENSE=/path/to/webx-license.json</pre>
<p>Tier: %s · License: %s · Expires: %s<br>
Subscriptions renew the license automatically — each billing cycle emails a fresh file.</p>
<p>Verify on the server: <code>GET /license</code></p>`,
			lic.Tier, lic.Tier, lic.ID, lic.Expires),
		"attachments": []map[string]string{{
			"filename": "webx-license.json",
			"content":  base64.StdEncoding.EncodeToString(raw),
		}},
	}
	buf, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, "https://api.resend.com/emails", bytes.NewReader(buf))
	req.Header.Set("Authorization", "Bearer "+c.ResendKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("resend: %s: %s", resp.Status, b)
	}
	return nil
}
