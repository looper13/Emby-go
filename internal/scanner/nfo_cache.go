package scanner

import (
	"errors"
	"io/fs"
	"path/filepath"
	"sync"

	"emby-go/internal/nfo"
)

const scanNFOCacheLimit = 4096

// scanNFOCache 只在一次扫描中复用 NFO 读取结果。
//
// NFO 可能在扫描期间被刮削器替换，因此缓存项带有文件属性快照。每次
// 使用前仍会检查属性，处理前后的指纹复核继续负责发现读取期间的变化。
// 损坏结果不会跨扫描保留，修复文件后下一次扫描自然会重新读取。
type scanNFOCache struct {
	mu      sync.Mutex
	entries map[string]scanNFOEntry
	flights map[string]*scanNFOFlight
}

type scanNFOEntry struct {
	stamp fileStamp
	meta  nfo.MovieMeta
	err   error
}

type scanNFOFlight struct {
	done  chan struct{}
	entry scanNFOEntry
}

func newScanNFOCache() *scanNFOCache {
	return &scanNFOCache{entries: make(map[string]scanNFOEntry), flights: make(map[string]*scanNFOFlight)}
}

// read 返回缓存结果和本次实际发生的读取统计。缓存命中或等待其它 worker
// 完成时统计为零，避免把一次磁盘读取重复计入扫描性能。
func (cache *scanNFOCache) read(path string) (nfo.MovieMeta, nfo.ReadStats, error) {
	path = filepath.Clean(path)
	for {
		stamp, err := scanNFOFileStamp(path)
		if err != nil {
			return nfo.MovieMeta{}, nfo.ReadStats{}, err
		}

		cache.mu.Lock()
		if entry, ok := cache.entries[path]; ok && entry.stamp == stamp {
			cache.mu.Unlock()
			return entry.meta, nfo.ReadStats{}, entry.err
		}
		if flight := cache.flights[path]; flight != nil {
			done := flight.done
			cache.mu.Unlock()
			<-done
			continue
		}
		flight := &scanNFOFlight{done: make(chan struct{})}
		cache.flights[path] = flight
		cache.mu.Unlock()

		meta, stats, readErr := nfo.ReadWithStats(path)
		flight.entry = scanNFOEntry{stamp: stamp, meta: meta, err: readErr}

		cache.mu.Lock()
		if _, exists := cache.entries[path]; !exists && len(cache.entries) >= scanNFOCacheLimit {
			// 目录级回退元数据通常会在同一目录内复用。
			// 设置硬上限，避免超大扫描长期保留所有附属 NFO。
			for evicted := range cache.entries {
				delete(cache.entries, evicted)
				break
			}
		}
		cache.entries[path] = flight.entry
		delete(cache.flights, path)
		close(flight.done)
		cache.mu.Unlock()
		return meta, stats, readErr
	}
}

func scanNFOFileStamp(path string) (fileStamp, error) {
	stamp := fileStamp{Path: path}
	info, err := metadataStat(path)
	if errors.Is(err, fs.ErrNotExist) {
		stamp.Missing = true
		return stamp, nil
	}
	if err != nil {
		return fileStamp{}, err
	}
	stamp.Size = info.Size()
	stamp.Modified = info.ModTime().UnixNano()
	stamp.Mode = info.Mode()
	return stamp, nil
}
