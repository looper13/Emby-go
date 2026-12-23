package server

import (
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

type seasonNFOCache struct {
	mu      sync.Mutex
	max     int
	entries map[string]seasonNFOEntry
	flights map[seasonNFOKey]*seasonNFOFlight
}

func newSeasonNFOCache(max int) *seasonNFOCache {
	if max < 1 {
		max = 1
	}
	return &seasonNFOCache{max: max, entries: make(map[string]seasonNFOEntry), flights: make(map[seasonNFOKey]*seasonNFOFlight)}
}

func cloneSeasonMeta(meta nfo.MovieMeta) nfo.MovieMeta {
	meta.Genres = append([]string(nil), meta.Genres...)
	meta.Studios = append([]string(nil), meta.Studios...)
	return meta
}

func (cache *seasonNFOCache) read(path string, stamp seasonNFOStamp, version uint64, now time.Time, load func() (nfo.MovieMeta, error)) (nfo.MovieMeta, error) {
	key := seasonNFOKey{path: path, stamp: stamp, version: version}
	for {
		cache.mu.Lock()
		if entry, ok := cache.entries[path]; ok && entry.stamp == stamp && entry.version == version {
			if !entry.errOrExpired(now) {
				entry.used = now
				cache.entries[path] = entry
				cache.mu.Unlock()
				return cloneSeasonMeta(entry.meta), entry.err
			}
			delete(cache.entries, path)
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

func (cache *seasonNFOCache) putLocked(path string, entry seasonNFOEntry) {
	if _, exists := cache.entries[path]; !exists && len(cache.entries) >= cache.max {
		oldest := ""
		for candidate, current := range cache.entries {
			if oldest == "" || current.used.Before(cache.entries[oldest].used) {
				oldest = candidate
			}
		}
		if oldest != "" {
			delete(cache.entries, oldest)
		}
	}
	cache.entries[path] = entry
}

func (cache *seasonNFOCache) deleteMatching(matches func(string) bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for path := range cache.entries {
		if matches(path) {
			delete(cache.entries, path)
		}
	}
}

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
