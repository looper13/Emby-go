package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestManagedLoadContextCancelsWhenAllWaitersLeave verifies that the final
// cancelled waiter stops the shared loader and a later caller can retry.
func TestManagedLoadContextCancelsWhenAllWaitersLeave(t *testing.T) {
	managed := NewManaged(NewMemory(16))
	loadStarted := make(chan struct{})
	loadCancelled := make(chan struct{})
	loaderDone := make(chan struct{})
	var calls atomic.Int32
	load := func(loadCtx context.Context) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(loadStarted)
			<-loadCtx.Done()
			close(loadCancelled)
			close(loaderDone)
			return nil, loadCtx.Err()
		}
		return []byte("retry"), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := managed.LoadContext(ctx, "items:cancelled", time.Minute, load)
		result <- err
	}()
	select {
	case <-loadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("loader did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled caller returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled caller did not return")
	}
	select {
	case <-loadCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("load context was not cancelled")
	}
	select {
	case <-loaderDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled loader did not finish")
	}
	value, err := managed.LoadContext(context.Background(), "items:cancelled", time.Minute, load)
	if err != nil || string(value) != "retry" {
		t.Fatalf("retry value=%q err=%v", value, err)
	}
	if got := managed.Stats()["items"].LoadErrors; got != 0 {
		t.Fatalf("cancelled load errors=%d, want 0", got)
	}
}

// TestManagedLoadContextKeepsRunningForRemainingWaiter verifies that one
// cancelled caller does not stop a load still needed by another caller.
func TestManagedLoadContextKeepsRunningForRemainingWaiter(t *testing.T) {
	managed := NewManaged(NewMemory(16))
	loadStarted := make(chan struct{})
	releaseLoad := make(chan struct{})
	loadCancelled := make(chan struct{})
	var calls atomic.Int32
	load := func(loadCtx context.Context) ([]byte, error) {
		if calls.Add(1) != 1 {
			return nil, errors.New("follower started a second loader")
		}
		close(loadStarted)
		select {
		case <-releaseLoad:
			return []byte("shared"), nil
		case <-loadCtx.Done():
			close(loadCancelled)
			return nil, loadCtx.Err()
		}
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderResult := make(chan error, 1)
	go func() {
		_, err := managed.LoadContext(leaderCtx, "items:remaining", time.Minute, load)
		leaderResult <- err
	}()
	select {
	case <-loadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("leader loader did not start")
	}
	followerResult := make(chan struct {
		value []byte
		err   error
	}, 1)
	go func() {
		value, err := managed.LoadContext(context.Background(), "items:remaining", time.Minute, load)
		followerResult <- struct {
			value []byte
			err   error
		}{value, err}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for managed.Stats()["items"].Shared < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if managed.Stats()["items"].Shared != 1 {
		t.Fatal("follower did not join the leader flight")
	}
	cancelLeader()
	select {
	case err := <-leaderResult:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("leader cancellation returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled leader did not return")
	}
	select {
	case <-loadCancelled:
		t.Fatal("remaining waiter cancellation stopped the loader")
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseLoad)
	select {
	case result := <-followerResult:
		if result.err != nil || string(result.value) != "shared" {
			t.Fatalf("follower value=%q err=%v", result.value, result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("follower did not receive the shared result")
	}
	value, err := managed.LoadContext(context.Background(), "items:remaining", time.Minute, load)
	if err != nil || string(value) != "shared" {
		t.Fatalf("cached value=%q err=%v", value, err)
	}
}

// countingCache wraps a cache and counts backend reads for load-path tests.
type countingCache struct {
	backend Cache
	gets    atomic.Int64
}

// Get counts one backend read and returns the wrapped cache value.
func (c *countingCache) Get(key string) ([]byte, bool) {
	c.gets.Add(1)
	return c.backend.Get(key)
}

// Set stores value in the wrapped cache with the supplied TTL.
func (c *countingCache) Set(key string, value []byte, ttl time.Duration) {
	c.backend.Set(key, value, ttl)
}

// Delete removes key from the wrapped cache.
func (c *countingCache) Delete(key string) {
	c.backend.Delete(key)
}

// Clear removes all values from the wrapped cache.
func (c *countingCache) Clear() {
	c.backend.Clear()
}

// TestManagedLoadColdMissReadsBackendOnce checks the ordinary leader miss path.
func TestManagedLoadColdMissReadsBackendOnce(t *testing.T) {
	backend := &countingCache{backend: NewMemory(16)}
	managed := NewManaged(backend)
	loads := 0
	value, err := managed.Load(context.Background(), "items:cold", time.Minute, func() ([]byte, error) {
		loads++
		return []byte("result"), nil
	})
	if err != nil || string(value) != "result" {
		t.Fatalf("cold load value=%q err=%v", value, err)
	}
	if backend.gets.Load() != 1 || loads != 1 {
		t.Fatalf("backend gets=%d loads=%d, want one each", backend.gets.Load(), loads)
	}
	stats := managed.Stats()["items"]
	if stats.Misses != 1 || stats.Loads != 1 || stats.Hits != 0 || stats.Shared != 0 || stats.LoadErrors != 0 {
		t.Fatalf("unexpected cold-load stats %+v", stats)
	}
}

// TestManagedLoadConcurrentMissesShareLoader checks same-key singleflight behavior.
func TestManagedLoadConcurrentMissesShareLoader(t *testing.T) {
	const callers = 8
	backend := &countingCache{backend: NewMemory(16)}
	managed := NewManaged(backend)
	start := make(chan struct{})
	loadStarted := make(chan struct{})
	releaseLoad := make(chan struct{})
	var loadOnce sync.Once
	var loads atomic.Int64
	type result struct {
		value string
		err   error
	}
	results := make(chan result, callers)
	for range callers {
		go func() {
			<-start
			value, err := managed.Load(context.Background(), "items:shared", time.Minute, func() ([]byte, error) {
				loads.Add(1)
				loadOnce.Do(func() { close(loadStarted) })
				<-releaseLoad
				return []byte("shared result"), nil
			})
			results <- result{value: string(value), err: err}
		}()
	}
	close(start)
	<-loadStarted
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for managed.Stats()["items"].Shared != callers-1 {
		select {
		case <-deadline.C:
			t.Fatalf("only %d callers joined the load", managed.Stats()["items"].Shared)
		case <-time.After(time.Millisecond):
		}
	}
	close(releaseLoad)
	for range callers {
		got := <-results
		if got.err != nil || got.value != "shared result" {
			t.Fatalf("shared load value=%q err=%v", got.value, got.err)
		}
	}
	if loads.Load() != 1 || backend.gets.Load() != callers {
		t.Fatalf("loader calls=%d backend gets=%d, want one loader and %d initial reads", loads.Load(), backend.gets.Load(), callers)
	}
	stats := managed.Stats()["items"]
	if stats.Misses != callers || stats.Loads != 1 || stats.Shared != callers-1 || stats.Hits != 0 || stats.LoadErrors != 0 {
		t.Fatalf("unexpected shared-load stats %+v", stats)
	}
}
