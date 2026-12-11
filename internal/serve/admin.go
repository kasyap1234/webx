package serve

// admin.go — the tenancy admin surface: API key management, the usage
// report and the audit trail. Free tier is genuinely useful (metering, <=3
// keys); license-gated extras live behind s.license.Allows(...).

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/kasyap1234/webx/internal/license"
	"github.com/kasyap1234/webx/internal/store"
)

// manageKeys gates key management behind a store and the admin role.
func (s *Server) manageKeys(w http.ResponseWriter, r *http.Request) bool {
	if !s.needStore(w) {
		return false
	}
	if !s.canManage(r) {
		writeErr(w, http.StatusForbidden, "key management needs an admin key")
		return false
	}
	return true
}

// POST /keys {name, role?, rpm?, concurrency?, monthly_units?} → {id, key}
// The plaintext key is returned exactly once — only its sha256 persists.
func (s *Server) keysCreate(w http.ResponseWriter, r *http.Request) {
	if !s.manageKeys(w, r) {
		return
	}
	var req struct {
		Name         string `json:"name"`
		Role         string `json:"role"`
		RPM          int    `json:"rpm"`
		Concurrency  int    `json:"concurrency"`
		MonthlyUnits int64  `json:"monthly_units"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "body must be JSON {name}")
		return
	}
	if existing, err := s.store.ListKeys(r.Context()); err == nil &&
		len(existing) >= license.FreeMaxKeys && !s.license.Allows(license.FeatMultiKey) {
		s.writeLicenseErr(w, fmt.Sprintf(
			"free tier allows %d API keys — set WEBX_LICENSE for more", license.FreeMaxKeys))
		return
	}
	role := req.Role
	if role != "" && role != "member" && role != "admin" {
		writeErr(w, http.StatusBadRequest, "role must be member|admin")
		return
	}
	if role == "admin" && !s.license.Allows(license.FeatRBAC) {
		s.writeLicenseErr(w, "admin roles require a license (rbac)")
		return
	}
	raw := "webx_" + randHex(24)
	k := &store.APIKey{
		ID:           store.NewID(),
		Name:         req.Name,
		Prefix:       raw[:13],
		Hash:         hashKey(raw),
		Role:         role,
		RPM:          req.RPM,
		Concurrency:  req.Concurrency,
		MonthlyUnits: req.MonthlyUnits,
	}
	if k.Role == "" {
		k.Role = "member"
	}
	if err := s.store.CreateKey(r.Context(), k); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auth.keysChanged("")
	writeJSON(w, map[string]any{
		"success": true,
		"key":     raw, // shown once — store keeps only sha256
		"record":  k,
	})
}

func (s *Server) keysList(w http.ResponseWriter, r *http.Request) {
	if !s.manageKeys(w, r) {
		return
	}
	keys, err := s.store.ListKeys(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"success": true, "data": keys})
}

// DELETE /keys/{id} — also PATCH for disable/quota edits.
func (s *Server) keysDelete(w http.ResponseWriter, r *http.Request) {
	if !s.manageKeys(w, r) {
		return
	}
	id := r.PathValue("id")
	if err := s.store.DeleteKey(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auth.keysChanged(id)
	writeJSON(w, map[string]any{"success": true})
}

func (s *Server) keysPatch(w http.ResponseWriter, r *http.Request) {
	if !s.manageKeys(w, r) {
		return
	}
	var req struct {
		Name         *string `json:"name"`
		Role         *string `json:"role"`
		RPM          *int    `json:"rpm"`
		Concurrency  *int    `json:"concurrency"`
		MonthlyUnits *int64  `json:"monthly_units"`
		Disabled     *bool   `json:"disabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "body must be JSON")
		return
	}
	if req.Role != nil && *req.Role != "member" && *req.Role != "admin" {
		writeErr(w, http.StatusBadRequest, "role must be member|admin")
		return
	}
	if req.Role != nil && *req.Role == "admin" && !s.license.Allows(license.FeatRBAC) {
		s.writeLicenseErr(w, "admin roles require a license (rbac)")
		return
	}
	id := r.PathValue("id")
	err := s.store.UpdateKey(r.Context(), id, func(k *store.APIKey) {
		if req.Name != nil {
			k.Name = *req.Name
		}
		if req.Role != nil {
			k.Role = *req.Role
		}
		if req.RPM != nil {
			k.RPM = *req.RPM
		}
		if req.Concurrency != nil {
			k.Concurrency = *req.Concurrency
		}
		if req.MonthlyUnits != nil {
			k.MonthlyUnits = *req.MonthlyUnits
		}
		if req.Disabled != nil {
			k.Disabled = *req.Disabled
		}
	})
	if err != nil {
		writeErr(w, http.StatusNotFound, "key not found")
		return
	}
	s.auth.keysChanged(id) // PATCH takes effect immediately on this replica
	writeJSON(w, map[string]any{"success": true})
}

// GET /usage?days=30[&key=<id>] — the billing substrate's read side.
func (s *Server) usage(w http.ResponseWriter, r *http.Request) {
	if !s.needStore(w) {
		return
	}
	k := keyOf(r)
	if k == nil {
		writeErr(w, http.StatusUnauthorized, "auth required")
		return
	}
	// members see only their own usage; admins see all
	keyID := r.URL.Query().Get("key")
	if keyID != "" && !s.canManage(r) {
		writeErr(w, http.StatusForbidden, "usage of other keys needs admin")
		return
	}
	if keyID == "" && !s.canManage(r) {
		keyID = k.ID
	}
	days := 30
	fmt.Sscanf(r.URL.Query().Get("days"), "%d", &days)
	since := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	rows, err := s.store.UsageReport(r.Context(), since, keyID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"success": true, "data": rows, "since": since, "key": keyID,
	})
}

// GET /audit — license-gated compliance trail.
func (s *Server) audit(w http.ResponseWriter, r *http.Request) {
	if !s.needStore(w) {
		return
	}
	if !s.license.Allows(license.FeatAudit) {
		s.writeLicenseErr(w, "audit log requires a license")
		return
	}
	if !s.canManage(r) {
		writeErr(w, http.StatusForbidden, "audit needs an admin key")
		return
	}
	limit := 500
	fmt.Sscanf(r.URL.Query().Get("limit"), "%d", &limit)
	evs, err := s.store.ListAudit(r.Context(), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"success": true, "data": evs})
}

// ── helpers ──────────────────────────────────────────────────────────────

func hashKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
