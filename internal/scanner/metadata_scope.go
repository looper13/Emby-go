package scanner

import (
	"path/filepath"
	"strings"
	"sync"

	"emby-go/internal/store"
)

// scanMetadataScope 在一次扫描调用内缓存目录分类结果。
// 不跨扫描复用，避免监听期间 tvshow.nfo 或目录标记变化后继续使用旧结果。
type scanMetadataScope struct {
	mu         sync.Mutex
	television map[string]bool
	roots      map[string]string
}

func newScanMetadataScope() *scanMetadataScope {
	return &scanMetadataScope{television: make(map[string]bool), roots: make(map[string]string)}
}

func (scope *scanMetadataScope) isTelevisionSource(lib store.Library, source string) bool {
	if scope == nil {
		return isTelevisionSource(lib, source)
	}
	if lib.Type == store.LibraryTVShows {
		return true
	}
	if lib.Type != store.LibraryMixed {
		return false
	}
	base := strings.TrimSuffix(filepath.Base(source), filepath.Ext(source))
	if episodePattern.MatchString(base) {
		return true
	}
	key := filepath.Clean(filepath.Dir(source)) + "\x00" + filepath.Clean(lib.RootForPath(source))
	scope.mu.Lock()
	value, ok := scope.television[key]
	scope.mu.Unlock()
	if ok {
		return value
	}
	value = isTelevisionDirectory(lib, source)
	scope.mu.Lock()
	if cached, exists := scope.television[key]; exists {
		value = cached
	} else {
		scope.television[key] = value
	}
	scope.mu.Unlock()
	return value
}

func (scope *scanMetadataScope) televisionRoot(lib store.Library, source string) string {
	if scope == nil {
		return televisionRoot(lib, source)
	}
	key := filepath.Clean(filepath.Dir(source))
	scope.mu.Lock()
	value, ok := scope.roots[key]
	scope.mu.Unlock()
	if ok {
		return value
	}
	value = televisionRoot(lib, source)
	scope.mu.Lock()
	if cached, exists := scope.roots[key]; exists {
		value = cached
	} else {
		scope.roots[key] = value
	}
	scope.mu.Unlock()
	return value
}
