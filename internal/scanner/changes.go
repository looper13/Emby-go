package scanner

import (
	"context"
	"errors"
	"fmt"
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
		return batch.scanDirectory(ctx, library, directory, false, target.ForceMetadata, files, onProgress)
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
	err = batch.scanDirectory(ctx, library, directory, true, target.ForceMetadata, nil, onProgress)
	return errors.Join(err, batch.flush())
}

func groupKey(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if match := cdPartPattern.FindStringSubmatch(base); match != nil {
		return filepath.Join(filepath.Dir(path), strings.ToLower(match[1]))
	}
	return strings.TrimSuffix(path, filepath.Ext(path)) + ".strm"
}

func affectedGroups(files []string) map[string]bool {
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
		}
	}
	return keys
}
