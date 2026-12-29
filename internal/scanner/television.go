package scanner

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"emby-go/internal/nfo"
	"emby-go/internal/store"
)

var episodePattern = regexp.MustCompile(`(?i)(?:^|[ ._-])S([0-9]{1,3})[ ._-]*E([0-9]{1,4})(?:$|[^0-9])`)
var seasonFolderPattern = regexp.MustCompile(`(?i)^(?:season|s)[ ._-]*([0-9]{1,3})$`)

func hasTVShowMarker(scope *scanMetadataScope, dir string) bool {
	marker := filepath.Join(dir, "tvshow.nfo")
	if stamp, ok := scope.initialNFOStamp(marker); ok {
		return !stamp.Missing && !stamp.Mode.IsDir()
	}
	info, err := os.Stat(marker)
	return err == nil && !info.IsDir()
}

func televisionRoot(lib store.Library, source string) string {
	return televisionRootWithScope(nil, lib, source)
}

func televisionRootWithScope(scope *scanMetadataScope, lib store.Library, source string) string {
	dir := filepath.Dir(source)
	root := lib.RootForPath(source)
	if root == "" {
		return dir
	}
	for current := dir; ; current = filepath.Dir(current) {
		if hasTVShowMarker(scope, current) {
			return current
		}
		if filepath.Clean(current) == filepath.Clean(root) || filepath.Dir(current) == current {
			break
		}
	}
	if seasonFolderPattern.MatchString(filepath.Base(dir)) || strings.EqualFold(filepath.Base(dir), "specials") {
		if filepath.Clean(dir) != filepath.Clean(root) {
			return filepath.Dir(dir)
		}
	}
	return dir
}

// isTelevisionSource reports whether source belongs to the TV hierarchy for lib.
// lib supplies the library content type, and source is the media file being classified.
// It uses the same folder and sidecar markers that the scanner uses to locate a series.
func isTelevisionSource(lib store.Library, source string) bool {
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
	return isTelevisionDirectory(lib, source)
}

// isTelevisionDirectory 检查同一目录内所有源文件共享的电视标记。
// 文件名中的单集模式由 isTelevisionSource 在调用此函数前处理。
func isTelevisionDirectory(lib store.Library, source string) bool {
	return isTelevisionDirectoryWithScope(nil, lib, source)
}

func isTelevisionDirectoryWithScope(scope *scanMetadataScope, lib store.Library, source string) bool {
	root := lib.RootForPath(source)
	for current := filepath.Dir(source); ; current = filepath.Dir(current) {
		if seasonFolderPattern.MatchString(filepath.Base(current)) || strings.EqualFold(filepath.Base(current), "specials") {
			return true
		}
		if hasTVShowMarker(scope, current) {
			return true
		}
		if filepath.Clean(current) == filepath.Clean(root) || filepath.Dir(current) == current {
			break
		}
	}
	return false
}

// metadataFallbackNFOs returns the ordered fallback NFO paths for source.
// lib controls whether directory-level movie.nfo applies, and explicitFallback is the CD-group fallback path when present.
// CD-group metadata keeps priority, while movie.nfo applies only outside TV paths.
func metadataFallbackNFOs(lib store.Library, source, explicitFallback string) []string {
	return metadataFallbackNFOsWithScope(nil, lib, source, explicitFallback)
}

func metadataFallbackNFOsWithScope(scope *scanMetadataScope, lib store.Library, source, explicitFallback string) []string {
	primary := strings.TrimSuffix(source, filepath.Ext(source)) + ".nfo"
	paths := make([]string, 0, 2)
	// appendUnique keeps an explicit CD-group fallback ahead of the directory fallback without repeating the primary path.
	appendUnique := func(path string) {
		cleanPath := filepath.Clean(path)
		cleanPrimary := filepath.Clean(primary)
		if path == "" || cleanPath == cleanPrimary || (runtime.GOOS == "windows" && strings.EqualFold(cleanPath, cleanPrimary)) {
			return
		}
		for _, existing := range paths {
			cleanExisting := filepath.Clean(existing)
			if cleanExisting == cleanPath || (runtime.GOOS == "windows" && strings.EqualFold(cleanExisting, cleanPath)) {
				return
			}
		}
		paths = append(paths, path)
	}
	appendUnique(explicitFallback)
	if !scope.isTelevisionSource(lib, source) {
		appendUnique(filepath.Join(filepath.Dir(source), "movie.nfo"))
	}
	return paths
}

func applyTelevision(movie *store.Movie, meta nfo.MovieMeta, lib store.Library, read func(string) (nfo.MovieMeta, error)) error {
	return applyTelevisionWithScope(movie, meta, lib, read, nil)
}

func applyTelevisionWithScope(movie *store.Movie, meta nfo.MovieMeta, lib store.Library, read func(string) (nfo.MovieMeta, error), scope *scanMetadataScope) error {
	episode := strings.EqualFold(meta.Root, "episodedetails") || meta.Season != nil || meta.Episode != nil
	if !episode && meta.Root != "movie" {
		return fmt.Errorf("源 NFO 必须是 movie 或 episodedetails: %s", movie.SourcePath)
	}
	if !episode {
		if lib.Type == store.LibraryTVShows {
			return fmt.Errorf("电视节目需要单集 NFO（episodedetails）: %s", movie.SourcePath)
		}
		return nil
	}
	if lib.Type != store.LibraryTVShows && lib.Type != store.LibraryMixed {
		return fmt.Errorf("单集不能加入影片库，请选择电视节目或混合内容: %s", movie.SourcePath)
	}
	season, number := -1, -1
	if match := episodePattern.FindStringSubmatch(strings.TrimSuffix(filepath.Base(movie.SourcePath), filepath.Ext(movie.SourcePath))); match != nil {
		season, _ = strconv.Atoi(match[1])
		number, _ = strconv.Atoi(match[2])
	}
	if meta.Season != nil && *meta.Season >= 0 && *meta.Season <= 1000 {
		season = *meta.Season
	}
	if meta.Episode != nil && *meta.Episode >= 1 && *meta.Episode <= 10000 {
		number = *meta.Episode
	}
	if season < 0 || season > 1000 || number < 1 || number > 10000 {
		return fmt.Errorf("单集缺少有效 season/episode: %s", movie.SourcePath)
	}
	root := scope.televisionRoot(lib, movie.SourcePath)
	tv := &store.Television{SeriesPath: root, Title: strings.TrimSpace(meta.ShowTitle), Season: season, Episode: number}
	parent, err := read(filepath.Join(root, "tvshow.nfo"))
	if err == nil {
		if !strings.EqualFold(parent.Root, "tvshow") {
			return &fs.PathError{Op: "校验 NFO", Path: filepath.Join(root, "tvshow.nfo"), Err: fmt.Errorf("tvshow.nfo 根节点必须是 tvshow")}
		}
		if parent.Title != "" {
			tv.Title = parent.Title
		}
		tv.OriginalTitle, tv.Plot, tv.Year = parent.OriginalTitle, parent.Plot, parent.Year
		if len(movie.Genres) == 0 {
			movie.Genres = parent.Genres
		}
		if len(movie.Studios) == 0 {
			movie.Studios = parent.Studios
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if tv.Title == "" {
		tv.Title = filepath.Base(root)
	}
	if movie.Title == "" {
		movie.Title = fmt.Sprintf("第 %d 集", number)
	}
	if meta.Aired != "" {
		movie.Premiere = meta.Aired
	}
	if movie.Year == 0 {
		movie.Year = tv.Year
	}
	movie.Television = tv
	return nil
}

// readLibraryMetadataState fingerprints the metadata files that can affect source in lib.
// lib supplies classification, source identifies the item, and fallback is its optional CD-group NFO path.
// The returned state includes tvshow.nfo for television sources because it supplies series metadata.
func readLibraryMetadataState(lib store.Library, source, fallback string) (metadataState, error) {
	return readLibraryMetadataStateWithScope(nil, lib, source, fallback)
}

func readLibraryMetadataStateWithScope(scope *scanMetadataScope, lib store.Library, source, fallback string) (metadataState, error) {
	return readLibraryMetadataStateInternal(scope, false, lib, source, fallback)
}

func readLibraryMetadataStateInitial(scope *scanMetadataScope, lib store.Library, source, fallback string) (metadataState, error) {
	return readLibraryMetadataStateInternal(scope, true, lib, source, fallback)
}

func readLibraryMetadataStateInternal(scope *scanMetadataScope, useInitialCache bool, lib store.Library, source, fallback string) (metadataState, error) {
	fallbacks := metadataFallbackNFOsWithScope(scope, lib, source, fallback)
	primaryFallback := ""
	if len(fallbacks) > 0 {
		primaryFallback = fallbacks[0]
	}
	var dependencies []string
	if len(fallbacks) > 1 {
		dependencies = append(dependencies, fallbacks[1:]...)
	}
	if lib.Type != store.LibraryTVShows && lib.Type != store.LibraryMixed {
		return readMetadataStateWithScope(scope, useInitialCache, source, primaryFallback, dependencies...)
	}
	root := scope.televisionRoot(lib, source)
	dependencies = append(dependencies, filepath.Join(root, "tvshow.nfo"))
	return readMetadataStateWithScope(scope, useInitialCache, source, primaryFallback, dependencies...)
}
