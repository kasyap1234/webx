package fetch

import (
	"container/list"
	"sync"
	"time"
)

// lruCache is a small concurrency-safe bounded LRU with optional per-entry
// TTL and an eviction hook. It backs the transport pool, the llms.txt probe
// cache and the robots cache — every long-lived map in the package that
// must not grow without bound.
type lruCache[K comparable, V any] struct {
	mu      sync.Mutex
	cap     int
	order   *list.List // front = most recently used
	items   map[K]*list.Element
	onEvict func(K, V)
	now     func() time.Time
}

type lruEntry[K comparable, V any] struct {
	key     K
	val     V
	expires time.Time // zero = never
}

func newLRU[K comparable, V any](capacity int, onEvict func(K, V)) *lruCache[K, V] {
	return &lruCache[K, V]{
		cap:     capacity,
		order:   list.New(),
		items:   make(map[K]*list.Element, capacity),
		onEvict: onEvict,
		now:     time.Now,
	}
}

// Get returns the live entry for k, refreshing its recency.
func (c *lruCache[K, V]) Get(k K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[k]
	if !ok {
		var zero V
		return zero, false
	}
	e := el.Value.(*lruEntry[K, V])
	if !e.expires.IsZero() && !c.now().Before(e.expires) {
		c.removeLocked(el)
		var zero V
		return zero, false
	}
	c.order.MoveToFront(el)
	return e.val, true
}

// Add stores v under k. ttl <= 0 means no expiry.
func (c *lruCache[K, V]) Add(k K, v V, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var exp time.Time
	if ttl > 0 {
		exp = c.now().Add(ttl)
	}
	if el, ok := c.items[k]; ok {
		e := el.Value.(*lruEntry[K, V])
		e.val, e.expires = v, exp
		c.order.MoveToFront(el)
		return
	}
	c.items[k] = c.order.PushFront(&lruEntry[K, V]{key: k, val: v, expires: exp})
	for c.order.Len() > c.cap {
		c.removeLocked(c.order.Back())
	}
}

// GetOrAdd returns the existing live entry for k or stores and returns
// build()'s result — atomically, so racing callers share one value.
func (c *lruCache[K, V]) GetOrAdd(k K, build func() V) V {
	if v, ok := c.Get(k); ok {
		return v
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		return el.Value.(*lruEntry[K, V]).val
	}
	v := build()
	c.items[k] = c.order.PushFront(&lruEntry[K, V]{key: k, val: v})
	for c.order.Len() > c.cap {
		c.removeLocked(c.order.Back())
	}
	return v
}

func (c *lruCache[K, V]) removeLocked(el *list.Element) {
	e := el.Value.(*lruEntry[K, V])
	c.order.Remove(el)
	delete(c.items, e.key)
	if c.onEvict != nil {
		c.onEvict(e.key, e.val)
	}
}

// Len reports the number of stored entries (expired ones included until
// touched).
func (c *lruCache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}
