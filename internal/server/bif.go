package server

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"emby-go/internal/bif"
	"emby-go/internal/store"
)

// bifMetadataCacheLimit bounds how many validated BIF indexes stay in memory.
const bifMetadataCacheLimit = 64

type bifMetadataCacheEntry struct {
	size     int64
	modTime  time.Time
	metadata bif.Metadata
	stored   time.Time
}

var bifMetadataCache = struct {
	mu      sync.Mutex
	entries map[string]bifMetadataCacheEntry
}{entries: make(map[string]bifMetadataCacheEntry)}

// cachedBIFMetadata returns validated BIF metadata for path, reusing a cached
// result while the file's size and mtime are unchanged. Invalidation happens
// automatically when a regenerated sidecar replaces the file (AtomicWrite/rename
// or rewrite changes mtime/size). The returned Timestamps slice is a fresh copy
// so callers cannot mutate the shared cache. Errors are not cached.
func cachedBIFMetadata(path string) (bif.Metadata, error) {
	if strings.TrimSpace(path) == "" {
		return bif.Metadata{}, errors.New("empty BIF path")
	}
	stat, err := os.Stat(path)
	if err != nil || !stat.Mode().IsRegular() {
		if err == nil {
			err = errors.New("BIF sidecar is not a regular file")
		}
		return bif.Metadata{}, err
	}
	size, modTime := stat.Size(), stat.ModTime()

	bifMetadataCache.mu.Lock()
	if entry, ok := bifMetadataCache.entries[path]; ok && entry.size == size && entry.modTime.Equal(modTime) {
		metadata := entry.metadata
		metadata.Timestamps = append([]uint32(nil), entry.metadata.Timestamps...)
		bifMetadataCache.mu.Unlock()
		return metadata, nil
	}
	bifMetadataCache.mu.Unlock()

	metadata, err := bif.ReadMetadata(path)
	if err != nil {
		return bif.Metadata{}, err
	}
	// Copy once for the cache so even in-process mutations of the returned slice
	// cannot corrupt cached metadata.
	cached := metadata
	cached.Timestamps = append([]uint32(nil), metadata.Timestamps...)
	bifMetadataCache.mu.Lock()
	if len(bifMetadataCache.entries) >= bifMetadataCacheLimit {
		var oldestKey string
		var oldestTime time.Time
		for key, entry := range bifMetadataCache.entries {
			if oldestKey == "" || entry.stored.Before(oldestTime) {
				oldestKey, oldestTime = key, entry.stored
			}
		}
		if oldestKey != "" {
			delete(bifMetadataCache.entries, oldestKey)
		}
	}
	bifMetadataCache.entries[path] = bifMetadataCacheEntry{size: size, modTime: modTime, metadata: cached, stored: time.Now()}
	bifMetadataCache.mu.Unlock()
	return metadata, nil
}

// movieBIFPath returns the ordinary-media BIF sidecar path for movie. The
// sidecar always stays beside the indexed NFO, with a source-basename fallback
// for pending or manually constructed movie records.
func movieBIFPath(movie store.Movie) string {
	nfoPath := strings.TrimSpace(movie.NFOPath)
	if nfoPath == "" {
		nfoPath = strings.TrimSuffix(movie.SourcePath, filepath.Ext(movie.SourcePath)) + ".nfo"
	}
	return bif.SidecarPath(nfoPath)
}

// bifSidecar serves an authenticated Roku BIF sidecar for one ordinary movie.
// id is the numeric Emby movie identifier. Missing, malformed, or invalid BIF
// files return 404 so clients can fall back to an empty thumbnail set.
func (a *App) bifSidecar(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	movie, err := a.db.Movie(id)
	if err != nil || !movie.IsVisible() || !a.db.CanAccessLibrary(movie.LibraryID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	path := movieBIFPath(movie)
	if path == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "preview not found"})
		return
	}
	if _, err := cachedBIFMetadata(path); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "preview not found"})
		return
	}
	file, err := os.Open(path)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "preview not found"})
		return
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		c.JSON(http.StatusNotFound, gin.H{"error": "preview not found"})
		return
	}
	c.Header("Content-Type", "application/octet-stream")
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeContent(c.Writer, c.Request, "index.bif", stat.ModTime(), file)
}
