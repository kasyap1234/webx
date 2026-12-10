package docs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Export copies every installed pack into dir under its release-asset name
// and writes dir/index.json, merging with an index.json already there (packs
// of other versions stay listed; rebuilt ones are replaced). The result is
// exactly what a Puller's base URL serves.
func (s Store) Export(dir string) (*RemoteIndex, error) {
	packs, err := s.List()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	idx := RemoteIndex{}
	switch b, err := os.ReadFile(filepath.Join(dir, "index.json")); {
	case err == nil:
		if err := json.Unmarshal(b, &idx); err != nil {
			return nil, fmt.Errorf("existing index.json: %w", err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	for _, m := range packs {
		sum, _, err := fileSHA256(s.DBPath(m.Ecosystem, m.Lib, m.Version))
		if err != nil || !strings.EqualFold(sum, m.SHA256) {
			continue // a damaged pack must never be published
		}
		entry := IndexEntry{Manifest: m, File: AssetName(m.Ecosystem, m.Lib, m.Version)}
		if err := copyFile(s.DBPath(m.Ecosystem, m.Lib, m.Version), filepath.Join(dir, entry.File)); err != nil {
			return nil, err
		}
		idx.Packs = slices.DeleteFunc(idx.Packs, func(e IndexEntry) bool {
			return e.Ecosystem == m.Ecosystem && e.Lib == m.Lib && e.Version == m.Version
		})
		idx.Packs = append(idx.Packs, entry)
	}
	slices.SortFunc(idx.Packs, func(a, b IndexEntry) int {
		if c := strings.Compare(a.Ecosystem+a.Lib, b.Ecosystem+b.Lib); c != 0 {
			return c
		}
		return cmpVersion(b.Version, a.Version)
	})
	idx.GeneratedAt = time.Now().UTC().Truncate(time.Second)
	b, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return nil, err
	}
	return &idx, writeFileAtomic(filepath.Join(dir, "index.json"), b)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".export-*")
	if err != nil {
		return err
	}
	_, err = io.Copy(tmp, in)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}
