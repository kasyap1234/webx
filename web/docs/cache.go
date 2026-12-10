package docs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// cacheTTL bounds how long a registry lookup is reused. "latest" answers
// change slowly; a day keeps `docs sync` cheap without going stale.
const cacheTTL = 24 * time.Hour

// Cache is a tiny on-disk TTL cache for registry lookups, keyed by URL.
// A nil *Cache is valid and caches nothing.
type Cache struct {
	Dir string
	TTL time.Duration
	now func() time.Time
}

// NewCache returns a cache rooted at dir with the default TTL.
func NewCache(dir string) *Cache { return &Cache{Dir: dir, TTL: cacheTTL, now: time.Now} }

// GetOrFetch returns the cached body for key when fresh, else calls fetch
// and stores its result. Cache write failures are not errors.
func (c *Cache) GetOrFetch(_ context.Context, key string, fetch func() ([]byte, error)) ([]byte, error) {
	if c == nil {
		return fetch()
	}
	sum := sha256.Sum256([]byte(key))
	path := filepath.Join(c.Dir, hex.EncodeToString(sum[:16])+".json")
	if st, err := os.Stat(path); err == nil && c.now().Sub(st.ModTime()) < c.TTL {
		if b, err := os.ReadFile(path); err == nil {
			return b, nil
		}
	}
	body, err := fetch()
	if err != nil {
		return nil, err
	}
	if os.MkdirAll(c.Dir, 0o755) == nil {
		_ = writeFileAtomic(path, body)
	}
	return body, nil
}

// writeFileAtomic writes via a temp file + rename so readers never see a
// partial file.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmp.Name())
		return werr
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// httpGet fetches u, failing on non-2xx and bodies larger than limit bytes.
func httpGet(ctx context.Context, hc *http.Client, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("GET %s: status %d", u, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("GET %s: body exceeds %d bytes", u, limit)
	}
	return body, nil
}
