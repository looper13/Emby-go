package cache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Counters struct {
	Hits             uint64  `json:"hits"`
	Misses           uint64  `json:"misses"`
	Loads            uint64  `json:"loads"`
	Shared           uint64  `json:"shared"`
	LoadErrors       uint64  `json:"load_errors"`
	LoadMilliseconds float64 `json:"load_milliseconds"`
}
type counters struct{ hits, misses, loads, shared, errors, nanos atomic.Uint64 }
type flight struct {
	done       chan struct{}
	data       []byte
	err        error
	waiters    int
	finished   bool
	publishing bool
	cancel     context.CancelFunc
}

// Managed separates response generations from authentication, measures lookups,
// and collapses concurrent loads without holding a lock during I/O.
type Managed struct {
	backend   Cache
	namespace string
	// l1 是进程内短 TTL 缓存，避免热接口每次请求都付一次 Redis 往返。
	// key 含 generation，Clear 递增 generation 即令全部旧 L1 条目失效。
	l1         *Memory
	generation atomic.Uint64
	// writeSeq lets a leader detect a backend write that completed after its first miss read.
	writeSeq atomic.Uint64
	mu       sync.Mutex
	flights  map[string]*flight
	metrics  sync.Map
}

func NewManaged(backend Cache) *Managed {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		panic(err)
	}
	return &Managed{
		backend: backend, namespace: hex.EncodeToString(id[:]), flights: make(map[string]*flight),
		l1: NewMemoryBounded(512, 8<<20, 64<<20),
	}
}

// l1TTL 计算本地 L1 条目的存活时间：不超过原 TTL，且最长 10s 以便外部直接写后端时最终收敛。
// ttl <= 0 表示后端不主动过期，这里仍取 10s 上限。
func l1TTL(ttl time.Duration) time.Duration {
	const maxL1TTL = 10 * time.Second
	if ttl <= 0 || ttl > maxL1TTL {
		return maxL1TTL
	}
	return ttl
}

func (m *Managed) key(key string) string {
	if strings.HasPrefix(key, "token:") || strings.HasPrefix(key, "apikey:") {
		return key
	}
	return "responses:" + m.namespace + ":" + strconv.FormatUint(m.generation.Load(), 10) + ":" + key
}
func (m *Managed) metric(key string) *counters {
	category, _, _ := strings.Cut(key, ":")
	// Fixed categories: never expose user-supplied values or tokens in metrics.
	switch category {
	case "token", "apikey", "items", "adminitems", "item", "entities", "similar", "libcover", "latest", "suggestions":
	default:
		category = "other"
	}
	if v, ok := m.metrics.Load(category); ok {
		return v.(*counters)
	}
	v, _ := m.metrics.LoadOrStore(category, &counters{})
	return v.(*counters)
}
func (m *Managed) Get(key string) ([]byte, bool) {
	data, ok := m.backend.Get(m.key(key))
	c := m.metric(key)
	if ok {
		c.hits.Add(1)
	} else {
		c.misses.Add(1)
	}
	return data, ok
}
func (m *Managed) Set(key string, data []byte, ttl time.Duration) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	physical := m.key(key)
	m.backend.Set(physical, data, ttl)
	if m.l1 != nil {
		m.l1.Set(physical, data, l1TTL(ttl))
	}
	m.writeSeq.Add(1)
}

// Delete 同时删除指定逻辑键在共享后端与本地 L1 中的条目。
// key 为未加命名空间的逻辑缓存键；无返回值，后端删除错误按 cache 后端约定忽略。
func (m *Managed) Delete(key string) {
	physical := m.key(key)
	m.backend.Delete(physical)
	if m.l1 != nil {
		m.l1.Delete(physical)
	}
}

// Clear invalidates responses only. Existing entries expire normally; no SCAN/DEL.
func (m *Managed) Clear() {
	m.generation.Add(1)
	if m.l1 != nil {
		m.l1.Clear()
	}
}

// Backend 暴露底层实现，供诊断端点读取 Redis 之类的运行时状态。
func (m *Managed) Backend() Cache { return m.backend }
func (m *Managed) Stats() map[string]Counters {
	out := map[string]Counters{}
	m.metrics.Range(func(k, v any) bool {
		c := v.(*counters)
		out[k.(string)] = Counters{c.hits.Load(), c.misses.Load(), c.loads.Load(), c.shared.Load(), c.errors.Load(), float64(c.nanos.Load()) / 1e6}
		return true
	})
	return out
}

// Load returns a cached value or shares one in-flight load for key.
// ctx cancels a caller waiting on another load. key identifies the logical value,
// ttl controls its cache lifetime, and load produces the value on a cache miss.
func (m *Managed) Load(ctx context.Context, key string, ttl time.Duration, load func() ([]byte, error)) ([]byte, error) {
	return m.LoadContext(ctx, key, ttl, func(context.Context) ([]byte, error) {
		return load()
	})
}

// LoadContext returns a cached value or shares one context-aware in-flight load for key.
// ctx cancels this caller's wait without cancelling a load that other callers still need.
// key identifies the logical value, ttl controls its cache lifetime, and load receives a
// shared context that is cancelled only after every waiter has abandoned the flight.
func (m *Managed) LoadContext(ctx context.Context, key string, ttl time.Duration, load func(context.Context) ([]byte, error)) ([]byte, error) {
	// Capture the physical generation before loading so invalidation racing with
	// an old request can never publish its result into the new generation.
	physical := m.key(key)
	if m.l1 != nil {
		if data, ok := m.l1.Get(physical); ok {
			m.metric(key).hits.Add(1)
			return data, nil
		}
	}
	writeSeq := m.writeSeq.Load()
	if data, ok := m.backend.Get(physical); ok {
		if m.l1 != nil {
			m.l1.Set(physical, data, l1TTL(ttl))
		}
		m.metric(key).hits.Add(1)
		return data, nil
	}
	c := m.metric(key)
	c.misses.Add(1)
	m.mu.Lock()
	if pending := m.flights[physical]; pending != nil {
		c.shared.Add(1)
		pending.waiters++
		m.mu.Unlock()
		return m.waitForFlight(ctx, physical, pending)
	}
	// A caller that arrived with an already-cancelled context must not create a
	// flight or count a loader attempt that can never be observed.
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	loadCtx, cancel := context.WithCancel(context.Background())
	pending := &flight{done: make(chan struct{}), err: errors.New("cache loader interrupted"), waiters: 1, cancel: cancel}
	m.flights[physical] = pending
	recheck := m.writeSeq.Load() != writeSeq
	m.mu.Unlock()
	go m.runFlight(physical, key, ttl, load, loadCtx, pending, recheck, c)
	return m.waitForFlight(ctx, physical, pending)
}

// waitForFlight waits for the shared loader or releases this caller's waiter reference.
// The final waiter cancels and removes the flight unless it is already publishing a value.
func (m *Managed) waitForFlight(ctx context.Context, physical string, pending *flight) ([]byte, error) {
	select {
	case <-pending.done:
		return pending.data, pending.err
	case <-ctx.Done():
		m.mu.Lock()
		if pending.finished {
			data, err := pending.data, pending.err
			m.mu.Unlock()
			return data, err
		}
		pending.waiters--
		if pending.waiters == 0 && !pending.publishing {
			if m.flights[physical] == pending {
				delete(m.flights, physical)
			}
			pending.cancel()
		}
		m.mu.Unlock()
		return nil, ctx.Err()
	}
}

// runFlight performs the shared recheck and load without holding m.mu during backend I/O.
// A successful value reserves a publishing phase so waiter cancellation cannot cancel a
// completed load halfway through its backend write.
func (m *Managed) runFlight(physical, key string, ttl time.Duration, load func(context.Context) ([]byte, error), loadCtx context.Context, pending *flight, recheck bool, c *counters) {
	defer pending.cancel()
	if err := loadCtx.Err(); err != nil {
		m.finishFlight(physical, pending, nil, err)
		return
	}
	// A completed load may have filled the backend between the first Get and
	// flight registration. Recheck only when a write completed in that window.
	if recheck {
		if data, ok := m.backend.Get(physical); ok {
			m.finishFlight(physical, pending, data, nil)
			return
		}
	}
	if err := loadCtx.Err(); err != nil {
		m.finishFlight(physical, pending, nil, err)
		return
	}
	start := time.Now()
	c.loads.Add(1)
	data, err := load(loadCtx)
	c.nanos.Add(uint64(time.Since(start)))
	if err == nil {
		m.mu.Lock()
		abandoned := pending.waiters == 0 && loadCtx.Err() != nil
		if !abandoned {
			pending.publishing = true
		}
		m.mu.Unlock()
		if !abandoned {
			// Keep the potentially slow backend write outside m.mu. The publishing
			// flag prevents a last waiter cancellation from cancelling this write.
			m.backend.Set(physical, data, ttl)
			if m.l1 != nil {
				m.l1.Set(physical, data, l1TTL(ttl))
			}
			m.writeSeq.Add(1)
			m.mu.Lock()
			pending.publishing = false
			m.mu.Unlock()
			m.finishFlight(physical, pending, data, nil)
			return
		}
	} else {
		m.mu.Lock()
		abandoned := pending.waiters == 0 && loadCtx.Err() != nil
		m.mu.Unlock()
		if !abandoned {
			c.errors.Add(1)
		}
	}
	m.finishFlight(physical, pending, data, err)
}

// finishFlight publishes a loader result and removes only the matching flight slot.
func (m *Managed) finishFlight(physical string, pending *flight, data []byte, err error) {
	m.mu.Lock()
	pending.data, pending.err = data, err
	pending.finished = true
	if m.flights[physical] == pending {
		delete(m.flights, physical)
	}
	close(pending.done)
	m.mu.Unlock()
}
