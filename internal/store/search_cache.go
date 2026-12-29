package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"emby-go/internal/cache"
)

type searchCountCache struct {
	once     sync.Once
	values   *cache.Memory
	revision atomic.Uint64
	users    sync.Map // user id -> revision of played/favorite filters
	mu       sync.Mutex
	flights  map[string]*searchCountFlight
}

// searchCountFlight shares one in-flight COUNT query among callers with the same key.
type searchCountFlight struct {
	done       chan struct{}
	count      int
	err        error
	waiters    int
	finished   bool
	publishing bool
	cancel     context.CancelFunc
}

func (s *Store) touchSearchUserData() {
	v, _ := s.searchCounts.users.LoadOrStore(s.UserID(), &atomic.Uint64{})
	v.(*atomic.Uint64).Add(1)
}

// Counts depend on filters and visibility, not sort order, random seed or page.
// Revisions in the key keep an old concurrent fill from surviving a write.
func (s *Store) cachedSearchCount(clause string, args []any, userData bool) (int, error) {
	return s.cachedSearchCountContext(context.Background(), clause, args, userData)
}

// cachedSearchCountContext returns a cached filtered count and shares one
// cancellable SQLite count query among callers with the same visibility key.
func (s *Store) cachedSearchCountContext(ctx context.Context, clause string, args []any, userData bool) (int, error) {
	c := &s.searchCounts
	c.once.Do(func() { c.values = cache.NewMemory(256) })
	var userRevision uint64
	if userData {
		if v, ok := c.users.Load(s.UserID()); ok {
			userRevision = v.(*atomic.Uint64).Load()
		}
	}
	payload, err := json.Marshal(struct {
		Clause       string
		Args         []any
		Access       string
		Revision     uint64
		UserRevision uint64
	}{clause, args, s.AccessVersion(), c.revision.Load(), userRevision})
	if err != nil {
		return 0, err
	}
	digest := sha256.Sum256(payload)
	key := hex.EncodeToString(digest[:])
	if value, ok := c.values.Get(key); ok {
		if count, err := strconv.Atoi(string(value)); err == nil {
			return count, nil
		}
	}
	c.mu.Lock()
	if c.flights == nil {
		c.flights = make(map[string]*searchCountFlight)
	}
	if pending := c.flights[key]; pending != nil {
		pending.waiters++
		c.mu.Unlock()
		return s.waitSearchCount(ctx, key, pending)
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return 0, err
	}
	loadCtx, cancel := context.WithCancel(context.Background())
	pending := &searchCountFlight{done: make(chan struct{}), waiters: 1, cancel: cancel}
	c.flights[key] = pending
	c.mu.Unlock()
	go s.runSearchCount(key, clause, args, loadCtx, pending)
	return s.waitSearchCount(ctx, key, pending)
}

// waitSearchCount waits for the count flight or releases this caller's waiter reference.
// The final waiter cancels and removes the flight unless its result is publishing.
func (s *Store) waitSearchCount(ctx context.Context, key string, pending *searchCountFlight) (int, error) {
	c := &s.searchCounts
	select {
	case <-pending.done:
		return pending.count, pending.err
	case <-ctx.Done():
		c.mu.Lock()
		if pending.finished {
			count, err := pending.count, pending.err
			c.mu.Unlock()
			return count, err
		}
		pending.waiters--
		if pending.waiters == 0 && !pending.publishing {
			if c.flights[key] == pending {
				delete(c.flights, key)
			}
			pending.cancel()
		}
		c.mu.Unlock()
		return 0, ctx.Err()
	}
}

// runSearchCount executes the SQLite count without holding the flight mutex.
// A successful value reserves a publishing phase so cancellation cannot race a cache write.
func (s *Store) runSearchCount(key, clause string, args []any, loadCtx context.Context, pending *searchCountFlight) {
	defer pending.cancel()
	c := &s.searchCounts
	if err := loadCtx.Err(); err != nil {
		s.finishSearchCount(key, pending, 0, err)
		return
	}
	// A previous flight can complete between the first cache read and flight
	// registration. Recheck after becoming leader before touching SQLite.
	if value, ok := c.values.Get(key); ok {
		if count, parseErr := strconv.Atoi(string(value)); parseErr == nil {
			s.finishSearchCount(key, pending, count, nil)
			return
		}
	}
	if err := loadCtx.Err(); err != nil {
		s.finishSearchCount(key, pending, 0, err)
		return
	}
	var count int
	err := s.db.QueryRowContext(loadCtx, "SELECT COUNT(*) FROM movies"+clause, args...).Scan(&count)
	if err == nil {
		c.mu.Lock()
		abandoned := pending.waiters == 0 && loadCtx.Err() != nil
		if !abandoned {
			pending.publishing = true
		}
		c.mu.Unlock()
		if !abandoned {
			c.values.Set(key, []byte(strconv.Itoa(count)), 30*time.Second)
			c.mu.Lock()
			pending.publishing = false
			c.mu.Unlock()
			s.finishSearchCount(key, pending, count, nil)
			return
		}
	}
	s.finishSearchCount(key, pending, count, err)
}

// finishSearchCount publishes a count result and removes only its matching flight slot.
func (s *Store) finishSearchCount(key string, pending *searchCountFlight, count int, err error) {
	c := &s.searchCounts
	c.mu.Lock()
	pending.count, pending.err = count, err
	pending.finished = true
	if c.flights[key] == pending {
		delete(c.flights, key)
	}
	close(pending.done)
	c.mu.Unlock()
}
