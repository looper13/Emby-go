package cache

import (
	"container/list"
	"sync"
	"time"
)

// Cache stores byte values by key and supports optional expiration.
type Cache interface {
	// Get returns a private copy of a cached value and whether the key exists.
	Get(string) ([]byte, bool)
	// Set stores a private copy of a value for the given TTL. Non-positive TTLs do not expire.
	Set(string, []byte, time.Duration)
	// Delete removes one cached key.
	Delete(string)
	// Clear removes all cached values.
	Clear()
}

// HealthReporter 由能报告运行时健康状况的后端实现（目前是 Redis）：
// 管理端设置页据此显示真实连通性与累计故障，而不是写死一个「在线」。
type HealthReporter interface {
	// Health reports whether the backend is currently reachable and its cumulative failure count.
	Health() (online bool, failures uint64)
}

// entry stores one value and its optional expiration in the LRU list.
type entry struct {
	key     string
	value   []byte
	expires time.Time
}

// Memory is a concurrency-safe LRU cache with optional entry and total payload limits.
type Memory struct {
	mu            sync.Mutex
	max           int
	maxEntryBytes int
	maxBytes      int64
	currentBytes  int64
	items         map[string]*list.Element
	order         *list.List
}

// NewMemory creates an in-memory LRU cache limited by entry count.
// max is the maximum number of entries. Values below one use the default of 256.
func NewMemory(max int) *Memory {
	if max < 1 {
		max = 256
	}
	return &Memory{max: max, items: map[string]*list.Element{}, order: list.New()}
}

// NewMemoryLimited creates an LRU cache with an optional per-entry payload limit.
// max is the maximum number of entries. maxEntryBytes at or below zero is unlimited.
func NewMemoryLimited(max, maxEntryBytes int) *Memory {
	return NewMemoryBounded(max, maxEntryBytes, 0)
}

// NewMemoryBounded creates an LRU cache with per-entry and total payload limits.
// max is the maximum number of entries. Non-positive byte limits are unlimited.
func NewMemoryBounded(max, maxEntryBytes, maxBytes int) *Memory {
	m := NewMemory(max)
	m.maxEntryBytes = maxEntryBytes
	if maxBytes > 0 {
		m.maxBytes = int64(maxBytes)
	}
	return m
}

// Get returns a private copy of a cached value and promotes a live entry to most-recently used.
func (m *Memory) Get(key string) ([]byte, bool) {
	m.mu.Lock()
	e, ok := m.items[key]
	if !ok {
		m.mu.Unlock()
		return nil, false
	}
	v := e.Value.(entry)
	if !v.expires.IsZero() && time.Now().After(v.expires) {
		m.remove(e)
		m.mu.Unlock()
		return nil, false
	}
	m.order.MoveToFront(e)
	m.mu.Unlock()
	// Set publishes a private copy and only replaces whole entries. The captured
	// bytes remain immutable after unlock, so large responses need no locked copy.
	return append([]byte(nil), v.value...), true
}

// Set stores a private copy of value and evicts least-recently used entries to honor configured limits.
// An oversized value removes any older entry for the same key and is not cached.
func (m *Memory) Set(key string, value []byte, ttl time.Duration) {
	// Avoid copying oversized entries; the byte limit is fixed at construction.
	if (m.maxEntryBytes > 0 && len(value) > m.maxEntryBytes) ||
		(m.maxBytes > 0 && int64(len(value)) > m.maxBytes) {
		m.mu.Lock()
		if e, ok := m.items[key]; ok {
			m.remove(e)
		}
		m.mu.Unlock()
		return
	}
	cp := append([]byte(nil), value...)
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.items[key]; ok {
		m.remove(e)
	}
	valueBytes := int64(len(cp))
	// Remove least-recently used entries until both configured bounds can hold the value.
	for len(m.items) >= m.max || (m.maxBytes > 0 && m.currentBytes > m.maxBytes-valueBytes) {
		m.remove(m.order.Back())
	}
	e := m.order.PushFront(entry{key: key, value: cp, expires: expiry(ttl)})
	m.items[key] = e
	m.currentBytes += valueBytes
}

// expiry returns a deadline for positive TTLs and a zero value for non-expiring entries.
func expiry(ttl time.Duration) time.Time {
	if ttl <= 0 {
		return time.Time{}
	}
	return time.Now().Add(ttl)
}

// Delete removes a key and updates the LRU and payload accounting.
func (m *Memory) Delete(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.items[key]; ok {
		m.remove(e)
	}
}

// Clear removes all cached values and resets payload accounting.
func (m *Memory) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = map[string]*list.Element{}
	m.order.Init()
	m.currentBytes = 0
}

// DeleteMatching removes matching entries without discarding unrelated LRU data.
// matches receives each key while the cache lock is held and must not call back into this cache.
func (m *Memory) DeleteMatching(matches func(string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, element := range m.items {
		if matches(key) {
			m.remove(element)
		}
	}
}

// remove removes an entry and adjusts payload accounting. The caller must hold m.mu.
func (m *Memory) remove(element *list.Element) {
	item := element.Value.(entry)
	delete(m.items, item.key)
	m.order.Remove(element)
	m.currentBytes -= int64(len(item.value))
}
