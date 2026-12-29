package scanner

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"emby-go/internal/store"
)

type walkedNFOEntry struct {
	exactBase string
	size      int64
	modified  int64
	mode      os.FileMode
}

// scanMetadataScope 在一次扫描调用内缓存目录分类与 WalkDir 已枚举的常规 NFO 属性。
// 不跨扫描复用，避免监听期间 tvshow.nfo、NFO 或目录标记变化后继续使用旧结果；
// 仅用于初筛 before 指纹，制备完成后的 after 复核仍直接重读磁盘 Stat。
type scanMetadataScope struct {
	mu            sync.Mutex
	television    map[string]bool
	roots         map[string]string
	walkedDirs    map[string]bool
	walkedNFOs    map[string]walkedNFOEntry
	uncertainNFOs map[string]bool
}

func newScanMetadataScope() *scanMetadataScope {
	return &scanMetadataScope{
		television:    make(map[string]bool),
		roots:         make(map[string]string),
		walkedDirs:    make(map[string]bool),
		walkedNFOs:    make(map[string]walkedNFOEntry),
		uncertainNFOs: make(map[string]bool),
	}
}

func normalizedDirKey(dir string) string {
	clean := filepath.Clean(dir)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func (scope *scanMetadataScope) recordWalkedDir(dir string) {
	if scope == nil {
		return
	}
	dirKey := normalizedDirKey(dir)
	scope.mu.Lock()
	scope.walkedDirs[dirKey] = true
	scope.mu.Unlock()
}

func (scope *scanMetadataScope) recordWalkedNFO(path string, entry fs.DirEntry) {
	if scope == nil {
		return
	}
	cleanPath := filepath.Clean(path)
	dirKey := normalizedDirKey(filepath.Dir(cleanPath))
	base := filepath.Base(cleanPath)
	key := dirKey + "\x00" + strings.ToLower(base)
	if !entry.Type().IsRegular() {
		// Symlinks or special files must resolve through os.Stat target semantics.
		scope.mu.Lock()
		scope.uncertainNFOs[key] = true
		scope.mu.Unlock()
		return
	}
	info, err := entry.Info()
	if err != nil {
		scope.mu.Lock()
		scope.uncertainNFOs[key] = true
		scope.mu.Unlock()
		return
	}
	recorded := walkedNFOEntry{
		exactBase: base,
		size:      info.Size(),
		modified:  info.ModTime().UnixNano(),
		mode:      info.Mode(),
	}
	scope.mu.Lock()
	if existing, exists := scope.walkedNFOs[key]; exists && existing.exactBase != base {
		scope.uncertainNFOs[key] = true
	} else {
		scope.walkedNFOs[key] = recorded
	}
	scope.mu.Unlock()
}

func (scope *scanMetadataScope) initialNFOStamp(rawPath string) (fileStamp, bool) {
	if scope == nil || !isDefaultMetadataStat() {
		return fileStamp{}, false
	}
	cleanPath := filepath.Clean(rawPath)
	dirKey := normalizedDirKey(filepath.Dir(cleanPath))
	base := filepath.Base(cleanPath)
	key := dirKey + "\x00" + strings.ToLower(base)
	scope.mu.Lock()
	walked := scope.walkedDirs[dirKey]
	uncertain := scope.uncertainNFOs[key]
	recorded, exists := scope.walkedNFOs[key]
	scope.mu.Unlock()
	if !walked || uncertain {
		return fileStamp{}, false
	}
	if !exists {
		return fileStamp{Path: rawPath, Missing: true}, true
	}
	if recorded.exactBase == base || runtime.GOOS == "windows" {
		return fileStamp{
			Path:     rawPath,
			Size:     recorded.size,
			Modified: recorded.modified,
			Mode:     recorded.mode,
		}, true
	}
	return fileStamp{}, false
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
	value = isTelevisionDirectoryWithScope(scope, lib, source)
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
	value = televisionRootWithScope(scope, lib, source)
	scope.mu.Lock()
	if cached, exists := scope.roots[key]; exists {
		value = cached
	} else {
		scope.roots[key] = value
	}
	scope.mu.Unlock()
	return value
}
