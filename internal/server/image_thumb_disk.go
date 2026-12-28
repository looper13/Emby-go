package server

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"path/filepath"
	"time"

	"emby-go/internal/cache"
)

const (
	// imageThumbDiskMaxBytes bounds the complete on-disk thumbnail cache to 512 MiB.
	imageThumbDiskMaxBytes int64 = 512 << 20
	// imageThumbDiskMaxEntries bounds the number of persisted thumbnail variants.
	imageThumbDiskMaxEntries = 10_000
	// imageThumbDiskMaxEntryBytes excludes unusually large variants from disk persistence.
	imageThumbDiskMaxEntryBytes int64 = 16 << 20
	// imageThumbDiskTTL expires variants after seven days without extending freshness on reads.
	imageThumbDiskTTL = 7 * 24 * time.Hour
)

// imageThumbDisk returns the per-server thumbnail disk cache, initializing it once.
// A cache directory failure is handled by cache.Files on access so it never blocks image serving.
func (a *App) imageThumbDisk() *cache.Files {
	a.imageThumbDiskOnce.Do(func() {
		if a.imgThumbFiles != nil {
			return
		}
		cfg := a.configSnapshot()
		dir := imageThumbCacheDirectory(cfg.DBPath, a.serverID)
		a.imgThumbFiles = cache.NewFiles(dir, imageThumbDiskMaxBytes, imageThumbDiskMaxEntries, imageThumbDiskMaxEntryBytes)
	})
	return a.imgThumbFiles
}

// imageThumbCacheDirectory returns a DB-adjacent cache directory separated by server identity.
// Cache filenames are hashed by cache.Files, so absolute source paths remain out of the directory tree.
func imageThumbCacheDirectory(dbPath, serverID string) string {
	db, err := filepath.Abs(dbPath)
	if err != nil {
		db = filepath.Clean(dbPath)
	}
	namespace := sha256.Sum256([]byte(db + "\x00" + serverID))
	return filepath.Join(filepath.Dir(db), ".work-cache", "image-thumbnails", hex.EncodeToString(namespace[:8]))
}

// loadCachedThumbnail checks the bounded memory cache, then restores an unexpired disk variant into memory.
func (a *App) loadCachedThumbnail(key string) ([]byte, bool) {
	if data, ok := a.imgThumb.Get(key); ok {
		return data, true
	}
	value, hit, err := a.imageThumbDisk().Get(key)
	if err != nil {
		a.imageThumbDiskWarning("read", err)
		return nil, false
	}
	if !hit || len(value.Data) == 0 {
		return nil, false
	}
	if remaining := time.Until(value.Expires); remaining > 0 {
		if remaining > imageThumbTTL {
			remaining = imageThumbTTL
		}
		a.imgThumb.Set(key, value.Data, remaining)
	}
	return value.Data, true
}

// storeCachedThumbnail fills the bounded memory cache and persists variants that fit the disk entry budget.
func (a *App) storeCachedThumbnail(key string, data []byte) {
	a.imgThumb.Set(key, data, imageThumbTTL)
	if len(data) == 0 || int64(len(data)) > imageThumbDiskMaxEntryBytes {
		return
	}
	value := cache.FileValue{Data: data, Expires: time.Now().Add(imageThumbDiskTTL)}
	if err := a.imageThumbDisk().Set(key, value); err != nil {
		a.imageThumbDiskWarning("write", err)
	}
}

// imageThumbDiskWarning logs the first disk cache failure while preserving the in-memory fallback.
func (a *App) imageThumbDiskWarning(stage string, err error) {
	a.imageThumbDiskWarnings.Do(func() {
		slog.Warn("缩略图磁盘缓存不可用，继续使用内存缓存", "stage", stage, "error", err)
	})
}
