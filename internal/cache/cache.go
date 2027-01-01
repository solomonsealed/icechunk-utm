// Package cache keeps loaded values within a limit of bytes.
package cache

import (
	"container/list"
	"sync"
)

// A Cache drops the values that were used longest ago once it holds more than
// its limit. Callers that need a value at the same time can share its load. It
// is safe for concurrent use.
type Cache[K comparable, V any] struct {
	max  int64
	size func(V) int64

	mu    sync.Mutex
	used  int64
	order list.List // of *item[K, V], the one used last first
	items map[K]*list.Element
	loads map[K]chan struct{} // closed when the load ends
}

type item[K comparable, V any] struct {
	key   K
	value V
	size  int64
}

// overhead is about what the cache needs for a value besides the value's size.
const overhead = 256

// New returns a cache that holds up to max bytes, where size tells how many a
// value takes.
func New[K comparable, V any](max int64, size func(V) int64) *Cache[K, V] {
	return &Cache[K, V]{max: max, size: size, items: map[K]*list.Element{}, loads: map[K]chan struct{}{}}
}

// Fits reports whether n values that take size bytes together can be in the
// cache at once.
func (c *Cache[K, V]) Fits(n int, size float64) bool {
	return size+float64(n)*overhead <= float64(c.max)
}

// Claim returns a value if the cache has it. Otherwise it returns a channel that
// is closed once another caller's load of it has ended, which may have failed.
// If that is nil too, the caller has to load the value and call Finish.
func (c *Cache[K, V]) Claim(k K) (v V, loading <-chan struct{}, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.items[k]; e != nil {
		c.order.MoveToFront(e)
		return e.Value.(*item[K, V]).value, nil, true
	}
	if l := c.loads[k]; l != nil {
		return v, l, false
	}
	c.loads[k] = make(chan struct{})
	return v, nil, false
}

// Finish ends the load of a value, and keeps the value if ok is set.
func (c *Cache[K, V]) Finish(k K, v V, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.loads[k])
	delete(c.loads, k)
	if !ok {
		return
	}
	it := &item[K, V]{k, v, c.size(v) + overhead}
	c.items[k] = c.order.PushFront(it)
	for c.used += it.size; c.used > c.max; {
		c.drop(c.order.Back())
	}
}

// Drop removes a value.
func (c *Cache[K, V]) Drop(k K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.items[k]; e != nil {
		c.drop(e)
	}
}

func (c *Cache[K, V]) drop(e *list.Element) {
	it := c.order.Remove(e).(*item[K, V])
	delete(c.items, it.key)
	c.used -= it.size
}

// Held returns how many values the cache has and how many bytes they take.
func (c *Cache[K, V]) Held() (n int, used int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items), c.used
}
