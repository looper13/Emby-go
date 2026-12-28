package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"emby-go/internal/store"
)

// RefreshTarget describes the changed files in one directory, or the entire
// directory tree when Files is empty. Directory is also used in diagnostics.
type RefreshTarget struct {
	Directory     string
	Files         []string
	ForceMetadata bool
}

// RefreshTargets shares a writer and one cache publication across the targets
// in a library. Targets are processed in caller order. Item failures protect
// the affected directory's index while other targets can still complete.
func RefreshTargets(ctx context.Context, database *store.Store, library store.Library, targets []RefreshTarget, onProgress func(Progress), continueOnError bool) (result Result, refreshErr error) {
	if len(targets) == 0 {
		return result, nil
	}
	if !library.IsDirectory() {
		return result, store.ErrLibraryCapability
	}
	batch := newScanBatch(database, newScanPerformance(library, library.Path, false, false))
	defer func() { refreshErr = batch.publish(library.ID, refreshErr) }()
	var errs []error
	for _, target := range targets {
		if ctx.Err() != nil {
			break
		}
		if err := batch.refreshTarget(ctx, library, target, onProgress); err != nil {
			errs = append(errs, fmt.Errorf("刷新目录失败: %s: %w", target.Directory, err))
			if !continueOnError {
				break
			}
		}
	}
	// Publish the prepared writes even after cancellation or a directory error.
	// The incomplete target remains eligible for retry by its caller.
	refreshErr = errors.Join(append(errs, batch.flush())...)
	if err := ctx.Err(); err != nil && !errors.Is(refreshErr, err) {
		refreshErr = errors.Join(refreshErr, err)
	}
	return batch.result, refreshErr
}

func (batch *scanBatch) refreshTarget(ctx context.Context, library store.Library, target RefreshTarget, onProgress func(Progress)) error {
	if len(target.Files) > 0 {
		directory, files, err := normalizeRefreshFiles(library, target.Files)
		if err != nil {
			return err
		}
		return batch.scanDirectory(ctx, library, directory, false, target.ForceMetadata, false, files, onProgress)
	}
	directory, err := normalizeRefreshDirectory(library, target.Directory)
	if err != nil {
		return err
	}
	// A recursive scope can overlap file targets, such as a tvshow.nfo
	// event followed by an episode event. Read the committed fingerprints.
	if err := batch.flush(); err != nil {
		return err
	}
	err = batch.scanDirectory(ctx, library, directory, true, target.ForceMetadata, false, nil, onProgress)
	return errors.Join(err, batch.flush())
}

func groupKey(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if match := cdPartPattern.FindStringSubmatch(base); match != nil {
		return filepath.Join(filepath.Dir(path), strings.ToLower(match[1]))
	}
	return strings.TrimSuffix(path, filepath.Ext(path)) + ".strm"
}

// affectedGroups returns source-group keys affected by a set of file events.
// library provides the content type and path roots, and files contains changed paths.
// A directory-level movie.nfo event also selects every non-television STRM
// source in that directory whose fallback metadata path is the changed file.
func affectedGroups(library store.Library, files []string) map[string]bool {
	return affectedGroupsWithScope(nil, library, files)
}

// affectedGroupsWithScope 在一次刷新事件批次内复用目录分类，避免对同目录
// 每个 STRM 重复统计祖先目录中的电视标记文件。
// scope 缓存目录分类且可为 nil，library 提供媒体库范围，files 包含变更文件。
// 返回受这些 STRM 或 NFO 事件影响的分组键。
func affectedGroupsWithScope(scope *scanMetadataScope, library store.Library, files []string) map[string]bool {
	keys := make(map[string]bool)
	for _, path := range files {
		extension := strings.ToLower(filepath.Ext(path))
		switch extension {
		case ".strm":
			keys[groupKey(path)] = true
		case ".nfo":
			base := strings.TrimSuffix(path, filepath.Ext(path))
			keys[groupKey(base+".strm")] = true
			keys[filepath.Join(filepath.Dir(path), strings.ToLower(filepath.Base(base)))] = true
			if strings.EqualFold(filepath.Base(path), "movie.nfo") {
				keys = addDirectoryMovieNFOGroupsWithScope(scope, library, path, keys)
			}
		}
	}
	return addAlternateVersionGroups(files, keys)
}

// addAlternateVersionGroups expands file events to the exact folder-name anchor when a supported alternate sibling changes.
// files contains changed STRM or NFO paths, and keys contains affected scan groups.
// It returns the expanded set so targeted scans refresh every source represented by the same movie.
func addAlternateVersionGroups(files []string, keys map[string]bool) map[string]bool {
	for _, path := range files {
		extension := strings.ToLower(filepath.Ext(path))
		if extension != ".strm" && extension != ".nfo" {
			continue
		}
		directory := filepath.Dir(path)
		folder := filepath.Base(directory)
		stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		if stem != folder {
			if _, ok := alternateVersionName(stem, folder); !ok {
				continue
			}
		}
		// A removed anchor still selects its old group so cleanup can preserve
		// protected user data or reconcile the surviving standalone siblings.
		keys[filepath.Join(directory, folder+".strm")] = true
	}
	return keys
}

// alternateVersionAnchorKey returns the normalized anchor key for a supported movie source family.
// path is an indexed or discovered STRM path. It returns an empty key for unrelated files and CD parts.
func alternateVersionAnchorKey(path string) string {
	directory := filepath.Dir(path)
	folder := filepath.Base(directory)
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if cdPartPattern.MatchString(stem) {
		return ""
	}
	if stem == folder {
		return filepath.Join(directory, folder+".strm")
	}
	if _, ok := alternateVersionName(stem, folder); ok {
		return filepath.Join(directory, folder+".strm")
	}
	return ""
}

// addDirectoryMovieNFOGroups adds source groups from the directory containing movieNFO to keys.
// library provides source classification, movieNFO is the changed sidecar path, and keys contains groups already selected by other events.
// It returns keys with every matching non-television STRM group added.
func addDirectoryMovieNFOGroups(library store.Library, movieNFO string, keys map[string]bool) map[string]bool {
	return addDirectoryMovieNFOGroupsWithScope(nil, library, movieNFO, keys)
}

func addDirectoryMovieNFOGroupsWithScope(scope *scanMetadataScope, library store.Library, movieNFO string, keys map[string]bool) map[string]bool {
	if library.Type == store.LibraryTVShows {
		return keys
	}
	entries, err := os.ReadDir(filepath.Dir(movieNFO))
	if err != nil {
		return keys
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".strm") {
			continue
		}
		source := filepath.Join(filepath.Dir(movieNFO), entry.Name())
		if sourceUsesMovieNFOFallbackWithScope(scope, library, source, movieNFO) {
			keys[groupKey(source)] = true
		}
	}
	return keys
}

// sourceUsesMovieNFOFallback reports whether movieNFO is an ordered metadata fallback for source in library.
// It excludes paths classified as television and returns false when no matching fallback exists.
func sourceUsesMovieNFOFallback(library store.Library, source, movieNFO string) bool {
	return sourceUsesMovieNFOFallbackWithScope(nil, library, source, movieNFO)
}

func sourceUsesMovieNFOFallbackWithScope(scope *scanMetadataScope, library store.Library, source, movieNFO string) bool {
	for _, fallback := range metadataFallbackNFOsWithScope(scope, library, source, "") {
		fallbackDirectoryMatches := filepath.Dir(fallback) == filepath.Dir(movieNFO)
		fallbackNameMatches := strings.EqualFold(filepath.Base(fallback), filepath.Base(movieNFO))
		if fallbackDirectoryMatches && fallbackNameMatches {
			return true
		}
	}
	return false
}
