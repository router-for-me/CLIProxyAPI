package helps

import (
	"container/list"
	"sync"
)

const defaultBoundedLRUCapacity = 1024

// BoundedLRU is a thread-safe bounded least-recently-used key/value cache.
type BoundedLRU[K comparable, V any] struct {
	mu       sync.Mutex
	capacity int
	order    *list.List
	items    map[K]*list.Element
}

type boundedLRUEntry[K comparable, V any] struct {
	key   K
	value V
}

// NewBoundedLRU returns a BoundedLRU holding at most capacity entries.
func NewBoundedLRU[K comparable, V any](capacity int) *BoundedLRU[K, V] {
	if capacity <= 0 {
		capacity = defaultBoundedLRUCapacity
	}
	return &BoundedLRU[K, V]{
		capacity: capacity,
		order:    list.New(),
		items:    make(map[K]*list.Element, capacity),
	}
}

// Get retrieves the value stored under key and refreshes its recency.
func (c *BoundedLRU[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil {
		return zero, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return zero, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*boundedLRUEntry[K, V]).value, true
}

// Set inserts or updates key with value, evicting the least recently used entry
// when the cache exceeds capacity.
func (c *BoundedLRU[K, V]) Set(key K, value V) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		elem.Value.(*boundedLRUEntry[K, V]).value = value
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&boundedLRUEntry[K, V]{key: key, value: value})
	c.items[key] = elem
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*boundedLRUEntry[K, V]).key)
	}
}

// Delete removes key from the cache if present.
func (c *BoundedLRU[K, V]) Delete(key K) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.order.Remove(elem)
		delete(c.items, key)
	}
}

// Purge removes all entries from the cache.
func (c *BoundedLRU[K, V]) Purge() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	clear(c.items)
}

// Len returns the current number of cached entries.
func (c *BoundedLRU[K, V]) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}
