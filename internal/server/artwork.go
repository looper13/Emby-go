package server

import (
	"path/filepath"
	"strings"
	"sync"
	"time"

	"emby-go/internal/imageutil"
	"emby-go/internal/store"
)

// Catalogs belong to requests, not the metadata index. Concurrent requests for
// the same directory share a load; invalidation separates old and new loads.
type artworkCatalog struct {
	images       *imageutil.ArtworkCatalog
	names        map[string]bool
	loaded, used time.Time
	version      uint64
	backdrops    bool
}
type artworkLoad struct {
	done    chan struct{}
	catalog *artworkCatalog
	err     error
}
type artworkCache struct {
	mu          sync.Mutex
	entries     map[string]*artworkCatalog
	loads       map[artworkLoadKey]*artworkLoad
	resolutions map[artworkResolutionKey]artworkResolution
	generation  uint64
}
type artworkLoadKey struct {
	directory           string
	backdrops           bool
	generation, version uint64
}

type artworkResolutionKey struct {
	source, directory                                             string
	version                                                       uint64
	backdrops                                                     bool
	itemType, status, manualPoster, manualLandscape, manualStills string
}

type artworkResolution struct {
	images       imageutil.ImagePaths
	tags         map[string]string
	loaded, used time.Time
}

func (a *App) artworkCache() *artworkCache {
	a.artworkOnce.Do(func() {
		a.artworks = &artworkCache{entries: map[string]*artworkCatalog{}, loads: map[artworkLoadKey]*artworkLoad{}, resolutions: map[artworkResolutionKey]artworkResolution{}}
	})
	return a.artworks
}

func cloneArtworkPaths(images imageutil.ImagePaths) imageutil.ImagePaths {
	images.Backdrops = append([]string(nil), images.Backdrops...)
	return images
}

func cloneArtworkTags(tags map[string]string) map[string]string {
	if len(tags) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(tags))
	for path, tag := range tags {
		cloned[path] = tag
	}
	return cloned
}

// resolved 返回缓存的解析结果视图；tags 克隆一份供后续校验，images 切片入库后不可变故只读共享。
// 调用方随后通过 artworkResolutionValid 对 tag 做一次进程内 posterTag 校验（posterTag 自身有缓存），
// 兼顾外部文件 mtime 变更时的即时可见性与低分配开销。
func (cache *artworkCache) resolved(key artworkResolutionKey, now time.Time) (artworkResolution, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry, ok := cache.resolutions[key]
	if !ok || now.Sub(entry.loaded) >= imageMetaTTL {
		if ok {
			delete(cache.resolutions, key)
		}
		return artworkResolution{}, false
	}
	entry.used = now
	cache.resolutions[key] = entry
	entry.tags = cloneArtworkTags(entry.tags)
	return entry, true
}

func (cache *artworkCache) storeResolved(key artworkResolutionKey, images imageutil.ImagePaths, tags map[string]string, now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.resolutions) >= 4096 {
		oldest := artworkResolutionKey{}
		var oldestTime time.Time
		for candidate, entry := range cache.resolutions {
			if oldestTime.IsZero() || entry.used.Before(oldestTime) {
				oldest, oldestTime = candidate, entry.used
			}
		}
		if !oldestTime.IsZero() {
			delete(cache.resolutions, oldest)
		}
	}
	cache.resolutions[key] = artworkResolution{images: cloneArtworkPaths(images), tags: cloneArtworkTags(tags), loaded: now, used: now}
}

func (cache *artworkCache) catalog(directory string, version uint64, backdrops bool) (*artworkCatalog, error) {
	path, now := cachePathKey(directory), time.Now()
	cache.mu.Lock()
	if entry := cache.entries[path]; entry != nil && entry.version == version && (!backdrops || entry.backdrops) && now.Sub(entry.loaded) < imageMetaTTL {
		entry.used = now
		cache.mu.Unlock()
		return entry, nil
	}
	key := artworkLoadKey{directory: path, generation: cache.generation, version: version, backdrops: backdrops}
	if pending := cache.loads[key]; pending != nil {
		cache.mu.Unlock()
		<-pending.done
		return pending.catalog, pending.err
	}
	pending := &artworkLoad{done: make(chan struct{})}
	cache.loads[key] = pending
	cache.mu.Unlock()
	var names []string
	var err error
	if backdrops {
		names, err = imageutil.ArtworkNames(directory)
	} else {
		names, err = imageutil.CoverNames(directory)
	}
	if err == nil {
		entry := &artworkCatalog{images: imageutil.NewArtworkCatalog(names), names: make(map[string]bool, len(names)), loaded: now, used: now, version: version, backdrops: backdrops}
		for _, name := range names {
			entry.names[cachePathKey(filepath.Join(directory, name))] = true
		}
		pending.catalog = entry
	}
	pending.err = err
	cache.mu.Lock()
	existing := cache.entries[path]
	if err == nil && cache.generation == key.generation && (backdrops || existing == nil || !existing.backdrops || existing.version != version) {
		count := len(pending.catalog.names)
		for existing, entry := range cache.entries {
			if existing == path || now.Sub(entry.loaded) >= imageMetaTTL {
				delete(cache.entries, existing)
			} else {
				count += len(entry.names)
			}
		}
		// Bound both directory count and total image names.
		for len(cache.entries) >= 256 || count > 200000 {
			oldest := ""
			for existing, entry := range cache.entries {
				if oldest == "" || entry.used.Before(cache.entries[oldest].used) {
					oldest = existing
				}
			}
			if oldest == "" {
				break
			}
			count -= len(cache.entries[oldest].names)
			delete(cache.entries, oldest)
		}
		if count <= 200000 {
			cache.entries[path] = pending.catalog
		}
	}
	delete(cache.loads, key)
	close(pending.done)
	cache.mu.Unlock()
	return pending.catalog, err
}

func (a *App) invalidateArtworkPaths(paths []string, recursive bool) {
	cache := a.artworkCache()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.generation++
	for _, path := range paths {
		directory := path
		if !recursive {
			directory = filepath.Dir(path)
		}
		if strings.EqualFold(filepath.Base(directory), "extrafanart") {
			directory = filepath.Dir(directory)
		}
		for existing := range cache.entries {
			if cachePathKey(directory) == existing || (recursive && withinCacheDirectory(cachePathKey(directory), existing)) {
				delete(cache.entries, existing)
			}
		}
		for key := range cache.resolutions {
			if cachePathKey(directory) == key.directory || (recursive && withinCacheDirectory(cachePathKey(directory), key.directory)) || manualArtworkAffected(key, path, recursive) {
				delete(cache.resolutions, key)
			}
		}
	}
}

func manualArtworkAffected(key artworkResolutionKey, changedPath string, recursive bool) bool {
	changed := cachePathKey(changedPath)
	for _, path := range append([]string{key.manualPoster, key.manualLandscape}, strings.Split(key.manualStills, "\x00")...) {
		if path == "" {
			continue
		}
		if path == changed || (recursive && withinCacheDirectory(changed, path)) {
			return true
		}
	}
	return false
}

func (a *App) movieArtwork(movie store.Movie) store.Movie {
	return a.resolveMovieArtwork(movie, true)
}

func (a *App) movieCovers(movie store.Movie) store.Movie {
	return a.resolveMovieArtwork(movie, false)
}

func artworkImagePaths(images imageutil.ImagePaths) []string {
	paths := make([]string, 0, len(images.Backdrops)+3)
	paths = append(paths, images.Poster, images.Landscape, images.Backdrop)
	paths = append(paths, images.Backdrops...)
	return paths
}

func (a *App) artworkResolutionTags(images imageutil.ImagePaths) map[string]string {
	tags := make(map[string]string)
	for _, path := range artworkImagePaths(images) {
		if path != "" {
			tags[cachePathKey(path)] = a.posterTag(path)
		}
	}
	return tags
}

func (a *App) artworkResolutionValid(resolution artworkResolution) bool {
	for _, path := range artworkImagePaths(resolution.images) {
		if path == "" {
			continue
		}
		expected, ok := resolution.tags[cachePathKey(path)]
		if !ok || a.posterTag(path) != expected {
			return false
		}
	}
	return true
}

func (a *App) resolveMovieArtwork(movie store.Movie, backdrops bool) store.Movie {
	if movie.SourcePath == "" {
		return movie
	}
	directory := movie.OutputDir
	if directory == "" {
		directory = filepath.Dir(movie.SourcePath)
	}
	version := a.diskVersion(directory)
	manualStills := ""
	manualPoster, manualLandscape := "", ""
	if movie.Status == "manual" {
		manualPoster = cachePathKey(movie.PosterPath)
		manualLandscape = cachePathKey(movie.LandscapePath)
		stills := movie.Backdrops()
		normalizedStills := make([]string, len(stills))
		for index, path := range stills {
			normalizedStills[index] = cachePathKey(path)
		}
		manualStills = strings.Join(normalizedStills, "\x00")
	}
	resolutionKey := artworkResolutionKey{
		source: cachePathKey(movie.SourcePath), directory: cachePathKey(directory), version: version, backdrops: backdrops,
		itemType: movie.ItemType(), status: movie.Status, manualPoster: manualPoster, manualLandscape: manualLandscape, manualStills: manualStills,
	}
	artwork := a.artworkCache()
	// directory version 已在 key 中（显式失效会递增或清 resolutions），无需重复调用 diskVersion；
	// 保留 artworkResolutionValid 的 posterTag 校验以捕获外部直接替换文件 mtime 的变化。
	if resolution, ok := artwork.resolved(resolutionKey, time.Now()); ok && a.artworkResolutionValid(resolution) {
		movie.PosterPath, movie.LandscapePath = resolution.images.Poster, resolution.images.Landscape
		movie.BackdropPath, movie.BackdropPaths = resolution.images.Backdrop, resolution.images.Backdrops
		return movie
	}
	catalog, err := artwork.catalog(directory, version, backdrops)
	if err != nil && backdrops {
		// Unavailable extra stills must not hide otherwise readable covers.
		catalog, err = artwork.catalog(directory, version, false)
	}
	if err != nil {
		return movie
	}
	exists := func(path string) bool { return catalog.names[cachePathKey(path)] && a.posterTag(path) != "0" }
	images := catalog.images.FindMovieCovers(movie.SourcePath, directory, exists)
	if backdrops {
		images = catalog.images.FindMovieImages(movie.SourcePath, directory, exists)
	}
	if movie.Status == "manual" {
		if images.Poster == "" && movie.PosterPath != "" && a.posterTag(movie.PosterPath) != "0" {
			images.Poster = movie.PosterPath
		}
		if images.Landscape == "" && movie.LandscapePath != "" && a.posterTag(movie.LandscapePath) != "0" {
			images.Landscape = movie.LandscapePath
		}
		if backdrops && len(images.Backdrops) == 0 {
			for _, path := range movie.Backdrops() {
				if a.posterTag(path) != "0" {
					images.Backdrops = append(images.Backdrops, path)
				}
			}
			if len(images.Backdrops) > 0 {
				images.Backdrop = images.Backdrops[0]
			}
		}
	}
	// Episodes commonly have only a thumbnail; expose it to Primary-only clients.
	if movie.ItemType() == "Episode" && images.Poster == "" {
		images.Poster = images.Landscape
	}
	artwork.storeResolved(resolutionKey, images, a.artworkResolutionTags(images), time.Now())
	movie.PosterPath, movie.LandscapePath = images.Poster, images.Landscape
	movie.BackdropPath, movie.BackdropPaths = images.Backdrop, images.Backdrops
	return movie
}

func (a *App) artReference(path string, wide bool) string {
	if !strings.EqualFold(filepath.Ext(path), ".strm") {
		return path
	}
	movie := a.resolveMovieArtwork(store.Movie{SourcePath: path, OutputDir: filepath.Dir(path)}, wide)
	if wide && movie.BackdropPath != "" {
		return movie.BackdropPath
	}
	return movie.PosterPath
}
