package server

import (
	"container/list"
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"

	"emby-go/internal/nfo"
)

const (
	seasonNFOCacheLimit = 4096
	seasonNFOCacheTTL   = imageMetaTTL
	seasonNFOErrorTTL   = 30 * time.Second
)

type seasonNFOStamp struct {
	size     int64
	modified int64
	mode     fs.FileMode
	missing  bool
}

type seasonNFOEntry struct {
	stamp   seasonNFOStamp
	version uint64
	meta    nfo.MovieMeta
	err     error
	loaded  time.Time
	used    time.Time
}

type seasonNFOKey struct {
	path    string
	stamp   seasonNFOStamp
	version uint64
}

type seasonNFOFlight struct {
	done  chan struct{}
	entry seasonNFOEntry
}

// seasonNFOCache 是按路径缓存季 NFO 元数据的并发安全 LRU 缓存。
// 命中（read）和写入（putLocked）都会把元素移到 order 链表头部，淘汰只需弹出尾部，复杂度 O(1)。
type seasonNFOCache struct {
	mu      sync.Mutex
	max     int
	entries map[string]seasonNFOEntry
	lru     map[string]*list.Element // path -> order 中的 *list.Element，值为 string 路径
	order   *list.List
	flights map[seasonNFOKey]*seasonNFOFlight
}

// newSeasonNFOCache 创建容量上限为 max 的季 NFO 缓存；max 小于 1 时按 1 处理。
func newSeasonNFOCache(max int) *seasonNFOCache {
	if max < 1 {
		max = 1
	}
	return &seasonNFOCache{
		max:     max,
		entries: make(map[string]seasonNFOEntry),
		lru:     make(map[string]*list.Element),
		order:   list.New(),
		flights: make(map[seasonNFOKey]*seasonNFOFlight),
	}
}

func cloneSeasonMeta(meta nfo.MovieMeta) nfo.MovieMeta {
	meta.Genres = append([]string(nil), meta.Genres...)
	meta.Studios = append([]string(nil), meta.Studios...)
	return meta
}

// read 读取 path 对应的季 NFO；命中且指纹/版本一致且未过期时直接返回并提升 LRU 热度，
// 否则合并并发请求（singleflight）执行 load 并写入缓存。stamp、version 用于失效校验，
// now 为当前时间，load 为实际读取函数。返回元数据副本及可能的加载错误。
func (cache *seasonNFOCache) read(path string, stamp seasonNFOStamp, version uint64, now time.Time, load func() (nfo.MovieMeta, error)) (nfo.MovieMeta, error) {
	key := seasonNFOKey{path: path, stamp: stamp, version: version}
	for {
		cache.mu.Lock()
		if entry, ok := cache.entries[path]; ok && entry.stamp == stamp && entry.version == version {
			if !entry.errOrExpired(now) {
				entry.used = now
				cache.entries[path] = entry
				if element := cache.lru[path]; element != nil {
					cache.order.MoveToFront(element)
				}
				cache.mu.Unlock()
				return cloneSeasonMeta(entry.meta), entry.err
			}
			cache.removeEntryLocked(path)
		}
		if flight := cache.flights[key]; flight != nil {
			done := flight.done
			cache.mu.Unlock()
			<-done
			return cloneSeasonMeta(flight.entry.meta), flight.entry.err
		}
		flight := &seasonNFOFlight{done: make(chan struct{})}
		cache.flights[key] = flight
		cache.mu.Unlock()

		meta, err := load()
		entry := seasonNFOEntry{stamp: stamp, version: version, meta: cloneSeasonMeta(meta), err: err, loaded: now, used: now}
		cache.mu.Lock()
		cache.putLocked(path, entry)
		delete(cache.flights, key)
		flight.entry = entry
		close(flight.done)
		cache.mu.Unlock()
		return meta, err
	}
}

func (entry seasonNFOEntry) errOrExpired(now time.Time) bool {
	if entry.err == nil {
		return now.Sub(entry.loaded) >= seasonNFOCacheTTL
	}
	return now.Sub(entry.loaded) >= seasonNFOErrorTTL
}

// removeEntryLocked 同时从 map 与 LRU 链表中移除 path；调用方须持有 cache.mu。
func (cache *seasonNFOCache) removeEntryLocked(path string) {
	delete(cache.entries, path)
	if element := cache.lru[path]; element != nil {
		cache.order.Remove(element)
		delete(cache.lru, path)
	}
}

// putLocked 写入 path 的缓存条目并维护 O(1) LRU 顺序与容量上限；调用方须持有 cache.mu。
func (cache *seasonNFOCache) putLocked(path string, entry seasonNFOEntry) {
	if element, exists := cache.lru[path]; exists {
		cache.order.MoveToFront(element)
	} else {
		cache.lru[path] = cache.order.PushFront(path)
		for len(cache.entries) >= cache.max {
			back := cache.order.Back()
			if back == nil {
				break
			}
			cache.removeEntryLocked(back.Value.(string))
		}
	}
	cache.entries[path] = entry
}

// deleteMatching 删除所有满足 matches 的路径缓存（清库等低频操作可遍历链表）。
func (cache *seasonNFOCache) deleteMatching(matches func(string) bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for path := range cache.entries {
		if matches(path) {
			cache.removeEntryLocked(path)
		}
	}
}

// len 返回当前缓存条目数量。
func (cache *seasonNFOCache) len() int {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return len(cache.entries)
}

func seasonNFOFileStamp(path string) (seasonNFOStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return seasonNFOStamp{missing: true}, nil
		}
		return seasonNFOStamp{}, err
	}
	return seasonNFOStamp{size: info.Size(), modified: info.ModTime().UnixNano(), mode: info.Mode()}, nil
}

func (a *App) readSeasonNFO(path string) (nfo.MovieMeta, error) {
	stamp, err := seasonNFOFileStamp(path)
	if err != nil {
		return nfo.MovieMeta{}, err
	}
	return a.seasonNFOCache().read(cachePathKey(path), stamp, a.diskVersion(path), time.Now(), func() (nfo.MovieMeta, error) {
		return nfo.Read(path)
	})
}
