package fulfill

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// maxSeen bounds the idempotency file; oldest claims are evicted first.
const maxSeen = 10000

// seenMu serialises every read-modify-write of any seen file in this process.
// webxl is a single-process service, so a mutex gives atomic check-and-set;
// running several replicas against one mailbox dir needs a shared store.
var seenMu sync.Mutex

// seenSet is a tiny persistent set of claimed idempotency keys.
type seenSet struct{ path string }

// claim atomically records id and reports whether the caller won the claim.
func (s *seenSet) claim(id string) (bool, error) {
	if id == "" {
		return false, errors.New("empty idempotency key")
	}
	seenMu.Lock()
	defer seenMu.Unlock()
	m, err := s.load()
	if err != nil {
		return false, err
	}
	if _, dup := m[id]; dup {
		return false, nil
	}
	m[id] = time.Now().UTC().Format(time.RFC3339Nano)
	return true, s.save(prune(m))
}

// release undoes a claim after a failed delivery so the provider's retry can
// succeed. Best effort: a failure here only risks a missed (never double) send.
func (s *seenSet) release(id string) {
	seenMu.Lock()
	defer seenMu.Unlock()
	m, err := s.load()
	if err != nil {
		return
	}
	delete(m, id)
	_ = s.save(m)
}

func (s *seenSet) load() (map[string]string, error) {
	m := map[string]string{}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// save writes via temp file + rename so a crash never leaves a torn file.
func (s *seenSet) save(m map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// prune evicts the oldest entries beyond maxSeen.
func prune(m map[string]string) map[string]string {
	if len(m) <= maxSeen {
		return m
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return m[keys[i]] < m[keys[j]] })
	for _, k := range keys[:len(m)-maxSeen] {
		delete(m, k)
	}
	return m
}
