package serve

// response.go — JSON response helpers shared by every handler.

import (
	"encoding/json"
	"net/http"
	"os"

	"github.com/kasyap1234/webx/web/fetch"
)

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"success": false, "error": msg})
}

// writeLicenseErr is writeErr for gated features — the 402 body carries where
// to buy a license so a blocked request is also the upsell.
func writeLicenseErr(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	json.NewEncoder(w).Encode(map[string]any{
		"success": false, "error": msg, "upgrade": upgradeURL(),
	})
}

// upgradeURL is where a free-tier deployment's operators buy a license.
// Operators reselling webx override it with WEBX_UPGRADE_URL.
func upgradeURL() string {
	if u := os.Getenv("WEBX_UPGRADE_URL"); u != "" {
		return u
	}
	return "https://github.com/kasyap1234/webx#pricing"
}

// needStore writes a 503 and returns false when no job store is attached —
// store-backed handlers call it first instead of dereferencing nil.
func (s *Server) needStore(w http.ResponseWriter) bool {
	if s.store != nil {
		return true
	}
	writeErr(w, http.StatusServiceUnavailable, "no job store configured")
	return false
}

// writeFetchErr surfaces a fetch failure with its stable machine code —
// payment_required carries the gate details so an agent's wallet layer can
// act; blocked_by_policy stays 403; everything else is a 502 upstream.
func writeFetchErr(w http.ResponseWriter, err error) {
	code := fetch.ErrorCode(err)
	status := http.StatusBadGateway
	switch code {
	case fetch.CodeBlockedByPolicy:
		status = http.StatusForbidden
	case fetch.CodePaymentRequired:
		status = http.StatusPaymentRequired
	case fetch.CodeInvalidURL, fetch.CodeUnsupportedType:
		status = http.StatusBadRequest
	case fetch.CodeRateLimited:
		status = http.StatusTooManyRequests
	}
	body := map[string]any{"success": false, "error": err.Error()}
	if code != "" {
		body["code"] = code
	}
	if p := fetch.PaymentOf(err); p != nil {
		body["payment"] = p
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
