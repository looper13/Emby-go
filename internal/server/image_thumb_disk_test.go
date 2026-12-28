package server

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"emby-go/internal/cache"
	"emby-go/internal/config"
)

// TestImageThumbDiskCachePersistsWithoutStoringSourcePaths verifies restart reuse and hashed disk filenames.
func TestImageThumbDiskCachePersistsWithoutStoringSourcePaths(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "service.db")
	sourcePath := filepath.Join(root, "private media", "poster image.jpg")
	key := "t:" + sourcePath + ":v3:etag:240x135:q82"
	want := []byte("generated webp bytes")

	first := &App{appState: &appState{
		cfg:      config.Config{DBPath: dbPath},
		serverID: "test-server",
		imgThumb: cache.NewMemory(4),
	}}
	first.storeCachedThumbnail(key, want)
	if got, ok := first.loadCachedThumbnail(key); !ok || !bytes.Equal(got, want) {
		t.Fatalf("first process cache got %q, hit=%t", got, ok)
	}

	second := &App{appState: &appState{
		cfg:      config.Config{DBPath: dbPath},
		serverID: "test-server",
		imgThumb: cache.NewMemory(4),
	}}
	if got, ok := second.loadCachedThumbnail(key); !ok || !bytes.Equal(got, want) {
		t.Fatalf("restarted process cache got %q, hit=%t", got, ok)
	}

	var fileNames []string
	err := filepath.WalkDir(imageThumbCacheDirectory(dbPath, "test-server"), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			fileNames = append(fileNames, entry.Name())
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if bytes.Contains(raw, []byte(sourcePath)) {
				t.Fatalf("cache file contains source path %q", sourcePath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fileNames) != 1 || strings.Contains(fileNames[0], "poster image") {
		t.Fatalf("cache filenames exposed source paths: %v", fileNames)
	}
}

// TestImageThumbDiskCacheSeparatesServerNamespaces verifies instances sharing one database use separate cache directories.
func TestImageThumbDiskCacheSeparatesServerNamespaces(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "service.db")
	first := imageThumbCacheDirectory(dbPath, "server-one")
	second := imageThumbCacheDirectory(dbPath, "server-two")
	if first == second {
		t.Fatalf("different server identities share cache directory %q", first)
	}
}

// TestImageThumbDiskCacheFailureKeepsMemoryFallback verifies disk errors leave generated thumbnails available in memory.
func TestImageThumbDiskCacheFailureKeepsMemoryFallback(t *testing.T) {
	root := t.TempDir()
	blocked := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(blocked, []byte("reserved"), 0600); err != nil {
		t.Fatal(err)
	}
	app := &App{appState: &appState{
		cfg:      config.Config{DBPath: filepath.Join(root, "service.db")},
		serverID: "test-server",
		imgThumb: cache.NewMemory(4),
		imgThumbFiles: cache.NewFiles(
			filepath.Join(blocked, "thumbnails"),
			imageThumbDiskMaxBytes,
			imageThumbDiskMaxEntries,
			imageThumbDiskMaxEntryBytes,
		),
	}}
	key := "t:poster.jpg:v1:etag:100x60:q80"
	want := []byte("available in memory")

	app.storeCachedThumbnail(key, want)
	if got, ok := app.loadCachedThumbnail(key); !ok || !bytes.Equal(got, want) {
		t.Fatalf("memory fallback got %q, hit=%t", got, ok)
	}
}
