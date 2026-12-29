package cache

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const fileHeaderSize = 44

type FileValue struct {
	Data    []byte
	Expires time.Time
}

type fileEntry struct {
	name    string
	size    int64
	expires time.Time
	touched time.Time
}

// expireScanInterval throttles full expiry scans so frequent Set calls do not
// repeatedly walk every index entry; reads still check expiry in memory.
const expireScanInterval = 10 * time.Second

// Files stores only hashed assets in a dedicated directory, never source paths.
// The bounded index is rebuilt lazily; complete files survive process restarts.
// mu protects entries/order/total only; file reads and temp writes run outside it.
type Files struct {
	mu                      sync.Mutex
	dir                     string
	maxBytes, maxEntryBytes int64
	maxEntries              int
	total                   int64
	entries                 map[string]*list.Element
	order                   *list.List
	initialized             bool
	lastExpire              time.Time
	now                     func() time.Time
}

func NewFiles(dir string, maxBytes int64, maxEntries int, maxEntryBytes int64) *Files {
	return &Files{dir: dir, maxBytes: maxBytes, maxEntries: maxEntries, maxEntryBytes: maxEntryBytes,
		entries: map[string]*list.Element{}, order: list.New(), now: time.Now}
}

func fileName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:]) + ".cache"
}

func ownedFile(name string) bool {
	if len(name) != 70 || !strings.HasSuffix(name, ".cache") {
		return false
	}
	_, err := hex.DecodeString(name[:64])
	return err == nil && strings.ToLower(name) == name
}

func fileHeader(expires time.Time, data []byte) []byte {
	header := make([]byte, fileHeaderSize)
	copy(header, "EGC1")
	binary.BigEndian.PutUint64(header[4:12], uint64(expires.UnixNano()))
	sum := sha256.Sum256(data)
	copy(header[12:], sum[:])
	return header
}

func headerExpiry(header []byte) (time.Time, bool) {
	if len(header) < fileHeaderSize || string(header[:4]) != "EGC1" {
		return time.Time{}, false
	}
	return time.Unix(0, int64(binary.BigEndian.Uint64(header[4:12]))), true
}

func (f *Files) initLocked() error {
	if f.initialized {
		return nil
	}
	dir, err := filepath.Abs(f.dir)
	if err != nil {
		return err
	}
	if f.maxEntries < 1 || f.maxBytes <= fileHeaderSize || f.maxEntryBytes < 1 {
		return errors.New("invalid asset cache limits")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("asset cache must be a real directory")
	}
	f.dir = dir
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	entries := []fileEntry{}
	for _, file := range files {
		name := file.Name()
		if !file.Type().IsRegular() || (!ownedFile(name) && !(strings.HasPrefix(name, ".asset-") && strings.HasSuffix(name, ".tmp"))) {
			continue
		}
		path := filepath.Join(dir, name)
		if !ownedFile(name) {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		info, err := file.Info()
		if err != nil {
			return err
		}
		handle, err := os.Open(path)
		if err != nil {
			return err
		}
		header := make([]byte, fileHeaderSize)
		_, readErr := io.ReadFull(handle, header)
		handle.Close()
		expires, valid := headerExpiry(header)
		if readErr != nil || !valid || !expires.After(f.now()) || info.Size() <= fileHeaderSize || info.Size() > f.maxEntryBytes+fileHeaderSize {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		entries = append(entries, fileEntry{name, info.Size(), expires, info.ModTime()})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].touched.Before(entries[j].touched) })
	f.entries, f.order, f.total = map[string]*list.Element{}, list.New(), 0
	for _, entry := range entries {
		f.entries[entry.name] = f.order.PushFront(entry)
		f.total += entry.size
	}
	if err := f.expireLocked(); err != nil {
		return err
	}
	if err := f.pruneLocked(f.maxBytes, f.maxEntries); err != nil {
		return err
	}
	f.initialized = true
	f.lastExpire = f.now()
	return nil
}

// removeLocked deletes one indexed cache file and drops it from the LRU list and map.
// element must belong to f.order and the caller must hold f.mu.
func (f *Files) removeLocked(element *list.Element) error {
	entry := element.Value.(fileEntry)
	path := filepath.Join(f.dir, entry.name)
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("asset cache entry is not a regular file")
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	delete(f.entries, entry.name)
	f.order.Remove(element)
	f.total -= entry.size
	return nil
}

func (f *Files) expireLocked() error {
	for element := f.order.Back(); element != nil; {
		previous := element.Prev()
		if !element.Value.(fileEntry).expires.After(f.now()) {
			if err := f.removeLocked(element); err != nil {
				return err
			}
		}
		element = previous
	}
	return nil
}

func (f *Files) pruneLocked(maxBytes int64, maxEntries int) error {
	for f.total > maxBytes || len(f.entries) > maxEntries {
		if err := f.removeLocked(f.order.Back()); err != nil {
			return err
		}
	}
	return nil
}

// Get reads a cached asset and promotes it to most-recently used.
// It checks map membership and TTL under f.mu, then releases the lock before
// reading and hashing file bytes. A concurrent overwrite or eviction during the
// unlocked window is detected by re-checking the published file size/mtime and
// is reported as a miss (or retried by the caller) rather than served stale.
func (f *Files) Get(key string) (FileValue, bool, error) {
	f.mu.Lock()
	if err := f.initLocked(); err != nil {
		f.mu.Unlock()
		return FileValue{}, false, err
	}
	name := fileName(key)
	element := f.entries[name]
	if element == nil {
		f.mu.Unlock()
		return FileValue{}, false, nil
	}
	entry := element.Value.(fileEntry)
	if !entry.expires.After(f.now()) {
		_ = f.removeLocked(element)
		f.mu.Unlock()
		return FileValue{}, false, nil
	}
	dir, maxBytes := f.dir, f.maxEntryBytes+fileHeaderSize
	f.mu.Unlock()

	// Disk I/O and hashing happen without holding f.mu so readers and writers
	// of other assets do not block on this file's read.
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		f.removeElementIfCurrent(name, element)
		return FileValue{}, false, nil
	}
	if err != nil {
		return FileValue{}, false, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return FileValue{}, false, errors.New("invalid asset cache file")
	}
	handle, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			f.removeElementIfCurrent(name, element)
			return FileValue{}, false, nil
		}
		return FileValue{}, false, err
	}
	data, err := io.ReadAll(io.LimitReader(handle, maxBytes+1))
	handle.Close()
	expires, valid := headerExpiry(data)
	if err != nil {
		return FileValue{}, false, err
	}
	if valid && len(data) > fileHeaderSize && int64(len(data)) <= maxBytes {
		// Keep SHA-256 verification: tests deliberately flip payload bits without
		// changing size or mtime granularity, and image caches must not serve corruption.
		sum := sha256.Sum256(data[fileHeaderSize:])
		valid = bytes.Equal(data[12:fileHeaderSize], sum[:]) && expires.After(f.now())
	} else {
		valid = false
	}
	// Verify the file on disk still matches what we read before trusting LRU state.
	after, statErr := os.Lstat(path)
	if statErr != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		if errors.Is(statErr, os.ErrNotExist) {
			f.removeElementIfCurrent(name, element)
		}
		return FileValue{}, false, nil
	}
	if !valid {
		if err := f.removeElementIfCurrent(name, element); err != nil {
			return FileValue{}, false, err
		}
		return FileValue{}, false, nil
	}

	touch := false
	var touchTime time.Time
	f.mu.Lock()
	if current := f.entries[name]; current != nil && current == element && f.initialized {
		now := f.now()
		if now.Sub(entry.touched) > 5*time.Minute {
			touch, touchTime = true, now
			entry.touched = now
			current.Value = entry
		}
		f.order.MoveToFront(current)
	}
	f.mu.Unlock()
	if touch {
		// Persist mtime outside the lock on a best-effort basis for restart ordering.
		_ = os.Chtimes(path, touchTime, touchTime)
	}
	return FileValue{data[fileHeaderSize:], expires}, true, nil
}

// removeElementIfCurrent removes element from the index only when it is still
// the live element for name, so a concurrent Set's fresh entry is never evicted
// by a stale reader. Returns removeLocked's error, or nil when already replaced.
func (f *Files) removeElementIfCurrent(name string, element *list.Element) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.initialized || f.entries[name] != element {
		return nil
	}
	return f.removeLocked(element)
}

// Delete removes the cached asset for key and its on-disk file, if present.
func (f *Files) Delete(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.initLocked(); err != nil {
		return err
	}
	if element := f.entries[fileName(key)]; element != nil {
		return f.removeLocked(element)
	}
	return nil
}

// Set writes value to a temporary file and atomically renames it into place
// without holding f.mu, then publishes it to the bounded LRU index under the lock.
// Full expiry sweeps are throttled to expireScanInterval; byte and entry limits
// are still enforced on every Set. A concurrent Get may briefly see the previous
// complete file until rename completes, which is safe and self-consistent.
func (f *Files) Set(key string, value FileValue) error {
	if len(value.Data) == 0 || int64(len(value.Data)) > f.maxEntryBytes || !value.Expires.After(f.now()) {
		return errors.New("invalid asset cache value")
	}
	name, size := fileName(key), int64(len(value.Data)+fileHeaderSize)
	if size > f.maxBytes {
		return errors.New("asset exceeds cache capacity")
	}
	f.mu.Lock()
	if err := f.initLocked(); err != nil {
		f.mu.Unlock()
		return err
	}
	dir := f.dir
	f.mu.Unlock()

	// Stage and write the complete file outside the mutex.
	file, err := os.CreateTemp(dir, ".asset-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(fileHeader(value.Expires, value.Data)); err == nil {
		_, err = file.Write(value.Data)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(file.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.initLocked(); err != nil {
		return err
	}
	if f.now().Sub(f.lastExpire) >= expireScanInterval {
		if err := f.expireLocked(); err != nil {
			return err
		}
		f.lastExpire = f.now()
	}
	oldSize, oldCount := int64(0), 0
	if old := f.entries[name]; old != nil {
		oldSize, oldCount = old.Value.(fileEntry).size, 1
		f.order.MoveToFront(old)
	}
	if err := f.pruneLocked(f.maxBytes-size+oldSize, f.maxEntries-1+oldCount); err != nil {
		return err
	}
	if old := f.entries[name]; old != nil {
		f.total -= old.Value.(fileEntry).size
		f.order.Remove(old)
	}
	f.entries[name] = f.order.PushFront(fileEntry{name, size, value.Expires, f.now()})
	f.total += size
	return nil
}
