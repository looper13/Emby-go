package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"emby-go/internal/regularfile"
)

// MaxSourceSize bounds the amount of STRM content accepted by the scanner.
// A STRM normally contains one URL line, so larger files are treated as invalid
// instead of being read without a memory bound.
const MaxSourceSize = 1 << 20

const (
	// sourceCacheMaxEntries 限制进程内 STRM 文本缓存的条目数。
	sourceCacheMaxEntries = 1024
	// sourceCacheMaxBytes 只缓存不超过 64 KiB 的小 STRM 文件，避免缓存大文件字节。
	sourceCacheMaxBytes = 64 << 10
	// sourceCacheTTL 缓存条目的兜底存活时间，命中前仍会校验文件大小与 mtime。
	sourceCacheTTL = 15 * time.Second
)

// ErrSourceTooLarge reports that a STRM file exceeds MaxSourceSize bytes.
var ErrSourceTooLarge = errors.New("STRM exceeds 1 MiB limit")

// readSourceFile reads one regular STRM file within the shared size limit.
// path identifies the local STRM file. The returned bytes are also used for
// the source fingerprint so URL parsing and hashing observe the same content.
func readSourceFile(path string) ([]byte, error) {
	file, err := regularfile.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxSourceSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxSourceSize {
		return nil, ErrSourceTooLarge
	}
	return data, nil
}

// ReadSourceWithHash reads the first URL line and SHA-256 fingerprint of the
// same bounded STRM bytes. hash changes whenever the STRM content changes,
// including changes that leave the first URL line untouched.
func ReadSourceWithHash(path string) (url, hash string, err error) {
	data, err := readSourceFile(path)
	if err != nil {
		return "", "", err
	}
	url, err = sourceLine(data)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(data)
	return url, hex.EncodeToString(sum[:]), nil
}

// sourceCacheEntry 保存一个小型 STRM 文件的首行结果及用于校验的文件元信息。
type sourceCacheEntry struct {
	url     string
	size    int64
	modTime time.Time
	stored  time.Time
}

// sourceCache 按清理后的路径缓存小型 STRM 的解析结果，容量有上限且并发安全。
var sourceCache = struct {
	mu    sync.Mutex
	items map[string]sourceCacheEntry
}{items: make(map[string]sourceCacheEntry)}

// sourceCacheKey 将文件路径规范化为缓存键（Windows 下路径不区分大小写）。
func sourceCacheKey(path string) string {
	cleaned := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

// getCachedSource 在文件仍为普通小文件且 size、mtime 与缓存一致时返回缓存的首行 URL。
// 返回值 ok 为 false 表示未命中，调用方应走磁盘读取。
func getCachedSource(key string, info os.FileInfo) (string, bool) {
	if info == nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > sourceCacheMaxBytes {
		return "", false
	}
	now := time.Now()
	sourceCache.mu.Lock()
	defer sourceCache.mu.Unlock()
	entry, ok := sourceCache.items[key]
	if !ok || now.Sub(entry.stored) > sourceCacheTTL || entry.size != info.Size() || !entry.modTime.Equal(info.ModTime()) {
		return "", false
	}
	return entry.url, true
}

// putCachedSource 将校验通过的小文件首行 URL 写入缓存；超过条目上限时清理过期或任意旧项。
func putCachedSource(key string, size int64, modTime time.Time, url string) {
	now := time.Now()
	sourceCache.mu.Lock()
	defer sourceCache.mu.Unlock()
	if len(sourceCache.items) >= sourceCacheMaxEntries {
		for k, entry := range sourceCache.items {
			if now.Sub(entry.stored) > sourceCacheTTL {
				delete(sourceCache.items, k)
			}
		}
		for k := range sourceCache.items {
			if len(sourceCache.items) < sourceCacheMaxEntries {
				break
			}
			delete(sourceCache.items, k)
		}
	}
	sourceCache.items[key] = sourceCacheEntry{url: url, size: size, modTime: modTime, stored: now}
}

// readCachedSource 先用一次 os.Stat 校验并尝试命中进程内缓存，未命中时复用 readSourceFile 读取。
// 读取后再次 Stat 确认文件在读取期间未被替换，避免把旧内容写成新 mtime 的缓存。
func readCachedSource(path string) (string, error) {
	key := sourceCacheKey(path)
	if info, err := os.Stat(path); err == nil {
		if cached, ok := getCachedSource(key, info); ok {
			return cached, nil
		}
		if info.Mode().IsRegular() && info.Size() >= 0 && info.Size() <= sourceCacheMaxBytes {
			data, err := readSourceFile(path)
			if err != nil {
				return "", err
			}
			parsed, lineErr := sourceLine(data)
			if lineErr != nil {
				return "", lineErr
			}
			after, statErr := os.Stat(path)
			if statErr == nil && after.Mode().IsRegular() && after.Size() == info.Size() && after.ModTime().Equal(info.ModTime()) {
				// 仅在读取前后文件元信息未变时写入缓存，避免缓存竞争期间的旧内容。
				putCachedSource(key, after.Size(), after.ModTime(), parsed)
			}
			return parsed, nil
		}
	}
	// Stat 失败、非普通文件或超大文件均回退原始读取逻辑，保持原有错误语义与大小上限。
	data, err := readSourceFile(path)
	if err != nil {
		return "", err
	}
	return sourceLine(data)
}

// sourceLine extracts and trims the first STRM line while preserving the
// historical behavior for a one-line file without a trailing newline.
func sourceLine(data []byte) (string, error) {
	text := string(data)
	line := text
	if index := strings.IndexByte(text, '\n'); index >= 0 {
		line = text[:index]
	}
	line = strings.TrimSpace(line)
	if line == "" && !strings.Contains(text, "\n") {
		return "", io.EOF
	}
	return line, nil
}
