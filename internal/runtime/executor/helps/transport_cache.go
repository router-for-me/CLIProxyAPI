package helps

import (
	"container/list"
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
)

// DefaultTransportCacheCapacity bounds how many transports a TransportCache keeps
// alive at once. Every cached transport owns an independent connection pool, so an
// unbounded cache would let idle sockets and the goroutines managing them grow
// without limit whenever keys churn, for example when a credential's proxy is
// rotated through the management API or when an SDK embedder supplies a freshly
// built base transport per request.
const DefaultTransportCacheCapacity = 64

// TransportCache memoizes HTTP transports under a comparable key using a bounded
// LRU. Evicting an entry closes its idle connections so neither the pool nor its
// background goroutines outlive the cache entry.
//
// The key type is generic so callers can mix value identity (a normalized proxy
// URL) with pointer identity (a base transport supplied by the caller) without the
// cache retaining either beyond the LRU window.
type TransportCache[K comparable] struct {
	mu       sync.Mutex
	capacity int
	// order keeps the most recently used entry at the front.
	order *list.List
	items map[K]*list.Element
}

type transportCacheEntry[K comparable] struct {
	key       K
	transport *http.Transport
	retired   atomic.Bool
}

// attachTransportRetirementGuard ensures a transport that has been evicted or
// closed from the cache cannot rebuild an idle pool if a descheduled caller
// performs a RoundTrip on it after eviction. In net/http, queueForIdleConn
// clears t.closeIdle before dialConn invokes DialContext/DialTLSContext;
// re-arming CloseIdleConnections inside the dial callback while retired is true
// leaves the in-flight connection open for the current request and causes
// tryPutIdleConn to close it immediately once the response finishes.
func attachTransportRetirementGuard(transport *http.Transport, retired *atomic.Bool) {
	if transport == nil || retired == nil {
		return
	}
	dial := transport.DialContext
	if dial == nil && transport.DialTLSContext == nil && transport.Dial == nil && transport.DialTLS == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	if dial != nil {
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if retired.Load() {
				transport.CloseIdleConnections()
			}
			return conn, nil
		}
	}
	if dialTLS := transport.DialTLSContext; dialTLS != nil {
		transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialTLS(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if retired.Load() {
				transport.CloseIdleConnections()
			}
			return conn, nil
		}
	}
}

// NewTransportCache returns a cache holding at most capacity transports. A
// non-positive capacity falls back to DefaultTransportCacheCapacity.
func NewTransportCache[K comparable](capacity int) *TransportCache[K] {
	if capacity <= 0 {
		capacity = DefaultTransportCacheCapacity
	}
	return &TransportCache[K]{
		capacity: capacity,
		order:    list.New(),
		items:    make(map[K]*list.Element, capacity),
	}
}

// Get returns the transport cached under key, invoking build outside the cache
// lock on a miss. Concurrent callers for the same key may run build in parallel,
// but only the first inserted transport is retained; duplicates have their idle
// connections closed so concurrent callers observe the same instance.
//
// A build error is propagated without being cached, so a later call can retry and
// a failed lookup never occupies a cache slot.
func (c *TransportCache[K]) Get(key K, build func() (*http.Transport, error)) (*http.Transport, error) {
	if c == nil {
		return nil, errors.New("transport cache: nil cache")
	}
	if build == nil {
		return nil, errors.New("transport cache: nil build function")
	}

	c.mu.Lock()
	if element, ok := c.items[key]; ok {
		c.order.MoveToFront(element)
		transport := element.Value.(*transportCacheEntry[K]).transport
		c.mu.Unlock()
		return transport, nil
	}
	c.mu.Unlock()

	transport, errBuild := build()
	if errBuild != nil {
		return nil, errBuild
	}
	if transport == nil {
		return nil, errors.New("transport cache: build returned no transport")
	}

	c.mu.Lock()
	// Double check in case key was populated while build was running.
	if element, ok := c.items[key]; ok {
		c.order.MoveToFront(element)
		existing := element.Value.(*transportCacheEntry[K]).transport
		c.mu.Unlock()
		if transport != existing {
			transport.CloseIdleConnections()
		}
		return existing, nil
	}

	entry := &transportCacheEntry[K]{key: key, transport: transport}
	attachTransportRetirementGuard(transport, &entry.retired)
	c.items[key] = c.order.PushFront(entry)
	evicted := c.evictLocked()
	c.mu.Unlock()

	for _, t := range evicted {
		t.CloseIdleConnections()
	}
	return transport, nil
}

// evictLocked drops least recently used entries until the cache fits its capacity,
// returning a slice of evicted transports to be closed outside the lock.
// Closing idle connections is what actually releases the evicted pool; in-flight
// requests still holding the transport are unaffected because CloseIdleConnections
// only reaps connections that are currently idle.
func (c *TransportCache[K]) evictLocked() []*http.Transport {
	var evicted []*http.Transport
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		entry := oldest.Value.(*transportCacheEntry[K])
		entry.retired.Store(true)
		delete(c.items, entry.key)
		evicted = append(evicted, entry.transport)
	}
	return evicted
}

// Len reports how many transports the cache currently holds.
func (c *TransportCache[K]) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// Contains reports whether key exists in the cache.
func (c *TransportCache[K]) Contains(key K) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.items[key]
	return ok
}

// CloseKey removes the transport cached under key (if present) and closes its idle connections.
// Returns true if the entry was found and closed.
func (c *TransportCache[K]) CloseKey(key K) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	element, ok := c.items[key]
	if !ok {
		c.mu.Unlock()
		return false
	}
	c.order.Remove(element)
	delete(c.items, key)
	entry := element.Value.(*transportCacheEntry[K])
	entry.retired.Store(true)
	transport := entry.transport
	c.mu.Unlock()

	transport.CloseIdleConnections()
	return true
}

// detachMatching removes every cached transport whose key satisfies predicate and returns
// the detached transports so callers can close idle connections outside outer locks.
func (c *TransportCache[K]) detachMatching(predicate func(key K) bool) []*http.Transport {
	if c == nil || predicate == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var toClose []*http.Transport
	var next *list.Element
	for element := c.order.Front(); element != nil; element = next {
		next = element.Next()
		entry := element.Value.(*transportCacheEntry[K])
		if predicate(entry.key) {
			c.order.Remove(element)
			entry.retired.Store(true)
			delete(c.items, entry.key)
			toClose = append(toClose, entry.transport)
		}
	}
	return toClose
}

// CloseMatching removes and closes idle connections for every cached transport whose key
// satisfies predicate. Returns the number of closed transports.
func (c *TransportCache[K]) CloseMatching(predicate func(key K) bool) int {
	toClose := c.detachMatching(predicate)
	for _, t := range toClose {
		t.CloseIdleConnections()
	}
	return len(toClose)
}

// Purge drops every entry and closes the idle connections it was holding.
func (c *TransportCache[K]) Purge() {
	if c == nil {
		return
	}
	c.mu.Lock()
	var toClose []*http.Transport
	for element := c.order.Front(); element != nil; element = element.Next() {
		entry := element.Value.(*transportCacheEntry[K])
		entry.retired.Store(true)
		toClose = append(toClose, entry.transport)
	}
	c.order.Init()
	c.items = make(map[K]*list.Element, c.capacity)
	c.mu.Unlock()

	for _, t := range toClose {
		t.CloseIdleConnections()
	}
}
