package cache

import (
	"testing"
	"time"
)

// TestMemoryTotalPayloadBudgetAndAccounting covers byte-budget eviction and all removal paths.
func TestMemoryTotalPayloadBudgetAndAccounting(t *testing.T) {
	cache := NewMemoryBounded(4, 4, 5)
	cache.Set("first", []byte("aa"), time.Hour)
	cache.Set("second", []byte("bb"), time.Hour)
	if _, ok := cache.Get("first"); !ok {
		t.Fatal("expected first entry to be present")
	}
	cache.Set("third", []byte("cc"), time.Hour)
	if _, ok := cache.Get("second"); ok {
		t.Fatal("byte-budget eviction did not remove the least-recently used entry")
	}
	assertPayloadBytes(t, cache, 4)

	cache.Set("first", []byte("x"), time.Hour)
	assertPayloadBytes(t, cache, 3)
	cache.Delete("first")
	assertPayloadBytes(t, cache, 2)

	cache.Set("expires", []byte("end"), time.Millisecond)
	time.Sleep(10 * time.Millisecond)
	if _, ok := cache.Get("expires"); ok {
		t.Fatal("expired entry was returned")
	}
	assertPayloadBytes(t, cache, 2)

	cache.DeleteMatching(func(key string) bool { return key == "third" })
	assertPayloadBytes(t, cache, 0)
	cache.Set("cleared", []byte("z"), time.Hour)
	cache.Clear()
	assertPayloadBytes(t, cache, 0)
}

// TestMemoryTotalPayloadBudgetRejectsOversizedReplacement verifies that a value larger than the total budget evicts stale data for its key.
func TestMemoryTotalPayloadBudgetRejectsOversizedReplacement(t *testing.T) {
	cache := NewMemoryBounded(4, 0, 3)
	cache.Set("key", []byte("old"), time.Hour)
	cache.Set("key", []byte("large"), time.Hour)
	if _, ok := cache.Get("key"); ok {
		t.Fatal("oversized replacement was cached")
	}
	assertPayloadBytes(t, cache, 0)
}

// assertPayloadBytes checks the byte counter while respecting the cache mutex.
func assertPayloadBytes(t *testing.T, cache *Memory, want int64) {
	t.Helper()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.currentBytes != want {
		t.Fatalf("payload bytes = %d, want %d", cache.currentBytes, want)
	}
}
