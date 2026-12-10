package serve

// auth.go — credential resolution. Fails closed: a store error is never
// read as "no auth configured". Table keys are cached briefly so the hot
// path does no database work; PATCH/DELETE invalidate the cache.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kasyap1234/webx/internal/license"
	"github.com/kasyap1234/webx/internal/store"
)

const (
	// keyCacheTTL bounds how stale a key edit can be on another replica.
	keyCacheTTL = 15 * time.Second
	// configuredTTL bounds how long "is any credential configured" is cached.
	configuredTTL = 5 * time.Second
)

// envKeyID identifies requests authenticated by the WEBX_API_KEY env var —
// the bootstrap credential that owns the deployment.
const envKeyID = "env"

// ctxKey carries the resolved API key through the request lifecycle.
type ctxKey struct{}

func keyOf(r *http.Request) *store.APIKey {
	if k, ok := r.Context().Value(ctxKey{}).(*store.APIKey); ok {
		return k
	}
	return nil
}

type cachedKey struct {
	key     *store.APIKey
	expires time.Time
}

type authenticator struct {
	store     store.Store
	envDigest [sha256.Size]byte
	hasEnv    bool

	mu         sync.RWMutex
	keys       map[string]cachedKey // sha256(token) → key
	configured bool
	checkedAt  time.Time
}

func newAuthenticator(st store.Store, envKey string) *authenticator {
	a := &authenticator{store: st, keys: map[string]cachedKey{}}
	if envKey != "" {
		a.envDigest, a.hasEnv = sha256.Sum256([]byte(envKey)), true
	}
	return a
}

// resolve maps a Bearer token to a key record. Order: env key (always
// admin, the deployment owner), then the api_keys table by sha256.
func (a *authenticator) resolve(ctx context.Context, r *http.Request) (*store.APIKey, bool) {
	auth := r.Header.Get("Authorization")
	tok := strings.TrimPrefix(auth, "Bearer ")
	if tok == "" || tok == auth {
		return nil, false
	}
	digest := sha256.Sum256([]byte(tok))
	// Comparing fixed-length digests keeps the compare constant-time
	// regardless of the secret's length.
	if a.hasEnv && subtle.ConstantTimeCompare(digest[:], a.envDigest[:]) == 1 {
		return &store.APIKey{ID: envKeyID, Name: "env-key", Role: "admin"}, true
	}
	if a.store == nil {
		return nil, false
	}
	hash := hex.EncodeToString(digest[:])
	if k := a.cached(hash); k != nil {
		return k, !k.Disabled
	}
	k, err := a.store.KeyByHash(ctx, hash)
	if err != nil || k == nil {
		return nil, false
	}
	a.mu.Lock()
	a.keys[hash] = cachedKey{key: k, expires: time.Now().Add(keyCacheTTL)}
	a.mu.Unlock()
	return k, !k.Disabled
}

func (a *authenticator) cached(hash string) *store.APIKey {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if c, ok := a.keys[hash]; ok && time.Now().Before(c.expires) {
		return c.key
	}
	return nil
}

// required reports whether any credential is configured. An open server (no
// env key, no table keys) serves unauthenticated — the honest self-host
// default. Any doubt (store error) answers true: fail closed.
func (a *authenticator) required(ctx context.Context) bool {
	if a.hasEnv {
		return true
	}
	if a.store == nil {
		return false
	}
	a.mu.RLock()
	fresh := time.Since(a.checkedAt) < configuredTTL
	configured := a.configured
	a.mu.RUnlock()
	if fresh {
		return configured
	}
	keys, err := a.store.ListKeys(ctx)
	if err != nil {
		return true
	}
	a.mu.Lock()
	a.configured, a.checkedAt = len(keys) > 0, time.Now()
	configured = a.configured
	a.mu.Unlock()
	return configured
}

// keysChanged drops cached state after a key was created, patched or
// deleted. id == "" invalidates only the configured flag (creation).
func (a *authenticator) keysChanged(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.checkedAt = time.Time{}
	if id == "" {
		return
	}
	for h, c := range a.keys {
		if c.key.ID == id {
			delete(a.keys, h)
		}
	}
}

// canManage — env key always admin; table keys need role=admin which itself
// is license-gated, keeping the free tier single-admin honest.
func (s *Server) canManage(r *http.Request) bool {
	k := keyOf(r)
	return k != nil && (k.ID == envKeyID || (k.Role == "admin" && s.license.Allows(license.FeatRBAC)))
}

// ownerID is the tenant a request's writes belong to ("" when unauthenticated).
func ownerID(r *http.Request) string {
	if k := keyOf(r); k != nil {
		return k.ID
	}
	return ""
}

// visibleOwner is the owner filter for reads: admins see every tenant's
// jobs, everyone else only their own.
func (s *Server) visibleOwner(r *http.Request) string {
	if s.canManage(r) {
		return store.AnyOwner
	}
	return ownerID(r)
}
