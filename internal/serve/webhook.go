package serve

// webhook.go — job-completion webhooks. Deliveries are tracked so shutdown
// can drain them, run on a dedicated client that never follows redirects
// (a 302 to an internal host must not become a request), and carry a
// timestamped HMAC so a captured delivery cannot be replayed indefinitely.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

const (
	webhookAttempts = 3
	webhookTimeout  = 10 * time.Second
	webhookPages    = 500
)

// webhookSender owns webhook delivery state.
type webhookSender struct {
	s      *Server
	client *http.Client
	wg     sync.WaitGroup
	ctx    context.Context // cancelled when shutdown gives up waiting
	cancel context.CancelFunc
}

func newWebhookSender(s *Server) *webhookSender {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // never tunnel a user-supplied URL through an ambient proxy
	// Dial through the policy: a hostname that resolves private at delivery
	// time (DNS rebinding) is refused even though CheckURL passed earlier.
	tr.DialContext = s.guard.Policy().Dialer(webhookTimeout).DialContext
	ctx, cancel := context.WithCancel(context.Background())
	return &webhookSender{
		s: s, ctx: ctx, cancel: cancel,
		client: &http.Client{
			Transport: tr,
			Timeout:   webhookTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Fire delivers the job's final record to hook in the background.
func (h *webhookSender) Fire(hook, jobID, secret string) {
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		h.deliver(hook, jobID, secret)
	}()
}

// Wait blocks until in-flight deliveries finish; if ctx expires first, the
// remaining ones are abandoned.
func (h *webhookSender) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		h.cancel()
		return ctx.Err()
	}
}

// sign returns the X-Webx-Signature value: HMAC-SHA256 over "ts.body".
// Receivers recompute it and reject stale X-Webx-Timestamp values.
func sign(secret, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func (h *webhookSender) payload(jobID string) ([]byte, error) {
	job, err := h.s.store.GetJob(h.ctx, jobID)
	if err != nil {
		return nil, err
	}
	pages, _ := h.s.store.Pages(h.ctx, jobID, webhookPages, 0)
	return json.Marshal(map[string]any{
		"id": job.ID, "kind": job.Kind, "status": job.Status,
		"total": job.Total, "completed": job.Done, "error": job.Error,
		"result": job.Result,
		"data":   pages,
	})
}

// deliver POSTs the payload with retries (3 attempts, 2s/8s backoff). The
// target is re-vetted at delivery time: policy or DNS may have changed since
// the job was submitted.
func (h *webhookSender) deliver(hook, jobID, secret string) {
	if err := h.s.checkTarget(h.ctx, hook); err != nil {
		slog.Warn("webx webhook: target refused", "job", jobID, "err", err)
		return
	}
	body, err := h.payload(jobID)
	if err != nil {
		return
	}
	if secret == "" {
		secret = os.Getenv("WEBX_WEBHOOK_SECRET")
	}
	for attempt := 0; attempt < webhookAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt*attempt) * 2 * time.Second): // 2s, 8s
			case <-h.ctx.Done():
				return
			}
		}
		retry, err := h.post(hook, secret, body)
		if err == nil && !retry {
			return
		}
		if errors.Is(err, errBadWebhookURL) {
			return // retrying a malformed target cannot help
		}
	}
	slog.Warn("webx webhook: delivery failed after retries", "job", jobID, "url", hook)
}

var errBadWebhookURL = errors.New("malformed webhook url")

// post makes one attempt. retry reports a transient failure (5xx); 2xx-4xx
// are final — a 4xx is the receiver's decision and redirects are never
// followed.
func (h *webhookSender) post(hook, secret string, body []byte) (retry bool, err error) {
	ctx, cancel := context.WithTimeout(h.ctx, webhookTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hook, bytes.NewReader(body))
	if err != nil {
		return false, errBadWebhookURL
	}
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		req.Header.Set("X-Webx-Timestamp", ts)
		req.Header.Set("X-Webx-Signature", sign(secret, ts, body))
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return true, err
	}
	resp.Body.Close()
	return resp.StatusCode >= 500, nil
}
