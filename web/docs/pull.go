package docs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// DefaultPacksURL hosts prebuilt packs as assets of the `docpacks` release.
const DefaultPacksURL = "https://github.com/kasyap1234/webx/releases/download/docpacks"

// Errors callers branch on.
var (
	ErrNotAvailable = errors.New("no prebuilt pack available")
	ErrChecksum     = errors.New("pack checksum mismatch")
)

const (
	maxPackBytes  = 2 << 30 // refuse anything larger than 2 GiB
	maxIndexBytes = 16 << 20
)

// PacksURL is Settings.PacksURL, else DefaultPacksURL.
func PacksURL() string {
	if u := current().PacksURL; u != "" {
		return strings.TrimRight(u, "/")
	}
	return DefaultPacksURL
}

// IndexEntry is one pack in the remote index.json.
type IndexEntry struct {
	Manifest
	File string `json:"file"` // asset name, relative to the base URL
}

// RemoteIndex is the published catalogue of prebuilt packs.
type RemoteIndex struct {
	GeneratedAt time.Time    `json:"generated_at"`
	Packs       []IndexEntry `json:"packs"`
}

var assetUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// AssetName is the flat release-asset name of a pack file. Release hosts
// rewrite unusual characters in asset names, so only [A-Za-z0-9._-] survive.
func AssetName(eco, lib, ver string) string {
	return assetUnsafe.ReplaceAllString(eco+"--"+lib+"--"+ver, "_") + ".db"
}

// Puller downloads prebuilt packs into a Store.
type Puller struct {
	HTTP    *http.Client
	BaseURL string
	Store   Store
}

// NewPuller returns a Puller for the configured base URL.
func NewPuller(s Store) *Puller {
	return &Puller{HTTP: &http.Client{Timeout: 10 * time.Minute}, BaseURL: PacksURL(), Store: s}
}

// Pull installs the prebuilt pack matching spec (latest matching version
// when spec.Version is empty or a prefix like "19"). The download is verified
// against the index's SHA-256 before it replaces anything. updated is false
// when an identical pack is already installed. Returns ErrNotAvailable when
// the index has no match and ErrChecksum on tampering.
func (p *Puller) Pull(ctx context.Context, spec Spec) (m *Manifest, updated bool, err error) {
	idx, err := p.index(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrNotAvailable, err)
	}
	entry, ok := idx.find(spec)
	if !ok {
		return nil, false, fmt.Errorf("%w: %s", ErrNotAvailable, spec)
	}
	if err := validate(entry.Ecosystem, entry.Lib, entry.Version); err != nil {
		return nil, false, err
	}
	if path := p.Store.DBPath(entry.Ecosystem, entry.Lib, entry.Version); p.Store.Has(entry.Ecosystem, entry.Lib, entry.Version) {
		if sum, _, err := fileSHA256(path); err == nil && strings.EqualFold(sum, entry.SHA256) {
			return &entry.Manifest, false, nil
		}
	}
	tmp, err := p.download(ctx, entry)
	if err != nil {
		return nil, false, err
	}
	defer os.Remove(tmp) // no-op once renamed into place
	if err := p.Store.install(tmp, entry.Manifest); err != nil {
		return nil, false, err
	}
	return &entry.Manifest, true, nil
}

// find picks the best entry for spec: exact version, else the newest
// version refining the spec's prefix, else (no version) the newest overall.
func (ri *RemoteIndex) find(spec Spec) (IndexEntry, bool) {
	var best *IndexEntry
	for i := range ri.Packs {
		e := &ri.Packs[i]
		if !spec.matches(e.Manifest) {
			continue
		}
		if spec.Version == e.Version {
			return *e, true
		}
		if best == nil || cmpVersion(e.Version, best.Version) > 0 {
			best = e
		}
	}
	if best == nil {
		return IndexEntry{}, false
	}
	return *best, true
}

// index fetches index.json, revalidating a cached copy by ETag.
func (p *Puller) index(ctx context.Context) (*RemoteIndex, error) {
	cache := filepath.Join(p.Store.CacheDir(), "remote-index-"+hashKey(p.BaseURL))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.BaseURL+"/index.json", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	cached, _ := os.ReadFile(cache + ".json")
	if etag, _ := os.ReadFile(cache + ".etag"); len(cached) > 0 && len(etag) > 0 {
		req.Header.Set("If-None-Match", string(etag))
	}
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body := cached
	switch {
	case resp.StatusCode == http.StatusNotModified && len(cached) > 0:
	case resp.StatusCode/100 == 2:
		if body, err = io.ReadAll(io.LimitReader(resp.Body, maxIndexBytes)); err != nil {
			return nil, err
		}
		if os.MkdirAll(p.Store.CacheDir(), 0o755) == nil {
			_ = writeFileAtomic(cache+".json", body)
			if etag := resp.Header.Get("ETag"); etag != "" {
				_ = writeFileAtomic(cache+".etag", []byte(etag))
			}
		}
	default:
		return nil, fmt.Errorf("index.json: status %d", resp.StatusCode)
	}
	var ri RemoteIndex
	if err := json.Unmarshal(body, &ri); err != nil {
		return nil, fmt.Errorf("index.json: %w", err)
	}
	return &ri, nil
}

func hashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// download streams the pack to a temp file next to the store, hashing as it
// goes, and rejects it unless the digest matches the index.
func (p *Puller) download(ctx context.Context, e IndexEntry) (string, error) {
	file := e.File
	if file == "" {
		file = AssetName(e.Ecosystem, e.Lib, e.Version)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.BaseURL+"/"+url.PathEscape(file), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("%w: %s: status %d", ErrNotAvailable, file, resp.StatusCode)
	}
	if err := os.MkdirAll(p.Store.Dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(p.Store.Dir, ".pull-*")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxPackBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
	case n > maxPackBytes:
		err = fmt.Errorf("pack %s exceeds %d bytes", file, int64(maxPackBytes))
	case !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), e.SHA256):
		err = fmt.Errorf("%w: %s", ErrChecksum, file)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}
