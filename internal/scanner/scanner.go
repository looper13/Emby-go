package scanner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"emby-go/internal/nfo"
	"emby-go/internal/store"
)

// AddedSource identifies one source that was successfully added to a library index.
type AddedSource struct {
	// LibraryID identifies the library containing the indexed source.
	LibraryID int64
	// Path is the absolute STRM path that was added.
	Path string
}

// Result contains scan counters, failures, and internal post-scan source identities.
type Result struct {
	// AddedSources contains newly indexed sources for internal post-scan work and is omitted from JSON responses.
	AddedSources []AddedSource `json:"-"`
	Success      int           `json:"success"`
	Pending      int           `json:"pending"`
	Incompatible int           `json:"incompatible"`
	Failed       int           `json:"failed"`
	Added        int           `json:"added"`
	Updated      int           `json:"updated"`
	Skipped      int           `json:"skipped"`
	Deleted      int           `json:"deleted"`
	Failures     []Failure     `json:"failures,omitempty"`
}

// ScanOptions controls destructive cleanup during a complete scan.
type ScanOptions struct {
	// ForceMetadata forces metadata to be reread for every discovered source.
	ForceMetadata bool
	// AllowEmptyRemoval authorizes deleting indexed sources when a configured root has no .strm candidates.
	// It defaults to false so an unavailable mounted library cannot erase its index.
	AllowEmptyRemoval bool
}

// ErrEmptyScanBlocked reports that a complete scan found no .strm files in a root that still has indexed sources.
var ErrEmptyScanBlocked = errors.New("scan cleanup blocked: configured library root has indexed sources but no .strm files")

// add merges scan counters, failures, and internal newly added sources into result.
// other provides another completed or pending scan result. It has no return value and appends slices to result.
func (result *Result) add(other Result) {
	result.Success += other.Success
	result.Pending += other.Pending
	result.Incompatible += other.Incompatible
	result.Failed += other.Failed
	result.Added += other.Added
	result.Updated += other.Updated
	result.Skipped += other.Skipped
	result.Deleted += other.Deleted
	result.AddedSources = append(result.AddedSources, other.AddedSources...)
	result.addFailures(other.Failures)
}

// candidate is one STRM path with its CD or same-directory version grouping identity.
type candidate struct {
	path     string
	base     string
	part     int
	groupKey string
	// anchor marks the exact folder-name primary STRM.
	anchor bool
	// versionName is the advertised label of a same-directory alternate.
	versionName string
}

// 扫描阶段。walk 阶段还没数完候选（Total 是已发现数），process 阶段的
// Total 才是本轮要处理的候选总数——管理端据此区分「在遍历」和「在处理」。
const (
	PhaseWalk    = "walk"
	PhaseProcess = "process"
)

// Progress 单次媒体库扫描的进度快照，供管理端轮询展示。
type Progress struct {
	LibraryID   int64  `json:"library_id"`
	LibraryName string `json:"library_name"`
	Phase       string `json:"phase,omitempty"`
	Total       int    `json:"total"`
	Done        int    `json:"done"`
	Current     string `json:"current"`
	Result      Result `json:"result"`
}

// walkProgressInterval 遍历阶段的进度回报间隔：大库首次遍历可能持续数分钟，
// 没有进度时管理端只能显示「0/0」，也不知道扫描是否还在跑。
const walkProgressInterval = 500 * time.Millisecond

var cdPartPattern = regexp.MustCompile(`(?i)^(.*?)[ ._-]+CD([1-9][0-9]*)$`)

// Scan 扫描媒体库，将同目录影片备选 STRM 挂到文件夹同名主源，并按 Emby stacking 语义处理 CD 分段。
// ctx 控制遍历和处理取消，s 提供扫描存储，lib 指定媒体库。
// 返回已完成的统计和错误。取消时保留已写入的批次并跳过删除阶段。
func Scan(ctx context.Context, s *store.Store, lib store.Library) (Result, error) {
	return ScanWithOptions(ctx, s, lib, ScanOptions{}, nil)
}

// ScanWithOptions 扫描媒体库根目录并按 opts 的清理选项对账索引。
// ctx 控制扫描取消，s 提供存储，lib 提供一个或多个扫描根目录，opts 设置强制读取和空清单删除许可，onProgress 接收扫描进度且可为 nil。
// 返回各根目录汇总的扫描统计和错误。默认禁止清空仍有索引的根目录。
func ScanWithOptions(ctx context.Context, s *store.Store, lib store.Library, opts ScanOptions, onProgress func(Progress)) (Result, error) {
	return scanWithProgress(ctx, s, lib, opts, onProgress)
}

// ScanWithProgress 与 Scan 相同，并通过 onProgress 回报遍历和处理进度。
// ctx 控制取消，s 提供存储，lib 指定媒体库，onProgress 接收进度且可为 nil。
// 返回已完成的统计和错误。空清单保护始终启用。
func ScanWithProgress(ctx context.Context, s *store.Store, lib store.Library, onProgress func(Progress)) (Result, error) {
	return ScanWithOptions(ctx, s, lib, ScanOptions{}, onProgress)
}

// RebuildWithProgress 强制重读媒体库内所有候选的元数据并回报进度。
// ctx 控制取消，s 提供存储，lib 指定媒体库，onProgress 接收进度且可为 nil。
// 返回扫描统计和错误。即使重建，空清单保护仍默认启用。
func RebuildWithProgress(ctx context.Context, s *store.Store, lib store.Library, onProgress func(Progress)) (Result, error) {
	return ScanWithOptions(ctx, s, lib, ScanOptions{ForceMetadata: true}, onProgress)
}

// scanWithProgress 扫描媒体库的各个根目录并合并扫描结果。
// ctx 控制取消，s 提供存储，lib 指定媒体库，opts 设置元数据和空清单策略，onProgress 接收进度且可为 nil。
// 返回所有根目录汇总的扫描统计和错误。
func scanWithProgress(ctx context.Context, s *store.Store, lib store.Library, opts ScanOptions, onProgress func(Progress)) (result Result, scanErr error) {
	if !lib.IsDirectory() {
		return result, store.ErrLibraryCapability
	}
	roots := lib.TraversalPaths()
	completed := 0
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return result, errors.Join(scanErr, err)
		}
		report := func(progress Progress) {
			if onProgress == nil {
				return
			}
			combined := result
			combined.add(progress.Result)
			progress.Result = combined
			progress.Done += completed
			progress.Total += completed
			onProgress(progress)
		}
		current, err := scanDirectory(ctx, s, lib, root, true, opts.ForceMetadata, opts.AllowEmptyRemoval, nil, report)
		result.add(current)
		completed += current.Added + current.Updated + current.Skipped + current.Failed
		if err != nil {
			// 某个媒体盘离线时保留其索引，其他根目录仍可以完成扫描。
			scanErr = errors.Join(scanErr, fmt.Errorf("扫描目录 %s 失败: %w", root, err))
		}
	}
	return result, scanErr
}

// RefreshDirectory 扫描指定媒体库目录并对账该范围内的来源。
// ctx 控制取消，s 提供存储，lib 指定媒体库，directory 指定库内目录，recursive 控制子目录遍历，onProgress 接收进度且可为 nil，forceMetadata 可选地强制重读元数据。
// 返回该目录的扫描统计和错误。空清单保护始终启用。
func RefreshDirectory(ctx context.Context, s *store.Store, lib store.Library, directory string, recursive bool, onProgress func(Progress), forceMetadata ...bool) (Result, error) {
	force := len(forceMetadata) > 0 && forceMetadata[0]
	directory, err := normalizeRefreshDirectory(lib, directory)
	if err != nil {
		return Result{}, err
	}
	return scanDirectory(ctx, s, lib, directory, recursive, force, false, nil, onProgress)
}

func normalizeRefreshDirectory(lib store.Library, directory string) (string, error) {
	libraryRoot := lib.RootForPath(directory)
	if libraryRoot == "" {
		return "", fmt.Errorf("刷新目录不在媒体库内: %s", directory)
	}
	root, err := filepath.Abs(libraryRoot)
	if err != nil {
		return "", err
	}
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, absolute)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("刷新目录不在媒体库内: %s", directory)
	}
	return filepath.Join(libraryRoot, relative), nil
}

// RefreshFiles rereads metadata for a set of files in one directory, including NFO updates that preserve mtime.
// ctx controls cancellation, s provides storage, lib identifies the library, files lists paths in one directory, and onProgress receives progress and may be nil.
// It returns the refresh statistics and any error. Empty inventory cleanup remains protected.
func RefreshFiles(ctx context.Context, s *store.Store, lib store.Library, files []string, onProgress func(Progress)) (Result, error) {
	return refreshFiles(ctx, s, lib, files, true, onProgress)
}

// ReconcileFiles checks metadata and source membership without forcing NFO reads.
// ctx controls cancellation, s provides storage, lib identifies the library, files lists paths in one directory, and onProgress receives progress and may be nil.
// It returns the refresh statistics and any error. Empty inventory cleanup remains protected.
func ReconcileFiles(ctx context.Context, s *store.Store, lib store.Library, files []string, onProgress func(Progress)) (Result, error) {
	return refreshFiles(ctx, s, lib, files, false, onProgress)
}

func refreshFiles(ctx context.Context, s *store.Store, lib store.Library, files []string, full bool, onProgress func(Progress)) (Result, error) {
	if len(files) == 0 {
		return Result{}, nil
	}
	directory, normalized, err := normalizeRefreshFiles(lib, files)
	if err != nil {
		return Result{}, err
	}
	return scanDirectory(ctx, s, lib, directory, false, full, false, normalized, onProgress)
}

func normalizeRefreshFiles(lib store.Library, files []string) (string, []string, error) {
	normalized := make([]string, 0, len(files))
	directory := ""
	for _, file := range files {
		libraryRoot := lib.RootForPath(file)
		if libraryRoot == "" {
			return "", nil, fmt.Errorf("刷新文件不在媒体库内: %s", file)
		}
		root, err := filepath.Abs(libraryRoot)
		if err != nil {
			return "", nil, err
		}
		absolute, err := filepath.Abs(file)
		if err != nil {
			return "", nil, err
		}
		relative, err := filepath.Rel(root, absolute)
		if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return "", nil, fmt.Errorf("刷新文件不在媒体库内: %s", file)
		}
		path := filepath.Join(libraryRoot, relative)
		if directory != "" && directory != filepath.Dir(path) {
			return "", nil, errors.New("局部刷新文件必须位于同一目录")
		}
		directory = filepath.Dir(path)
		normalized = append(normalized, path)
	}
	return directory, normalized, nil
}

// scanDirectory scans one directory and reconciles indexed sources within its scope.
// ctx controls cancellation, s provides storage, lib identifies the library, directory selects the path, recursive controls traversal, full forces metadata reads, allowEmptyRemoval authorizes deleting an indexed empty root, files scopes targeted refreshes, and onProgress receives progress and may be nil.
// It returns scan statistics and any walk, processing, or cleanup error.
func scanDirectory(ctx context.Context, s *store.Store, lib store.Library, directory string, recursive, full, allowEmptyRemoval bool, files []string, onProgress func(Progress)) (result Result, scanErr error) {
	if !lib.IsDirectory() {
		return result, store.ErrLibraryCapability
	}
	batch := newScanBatch(s, newScanPerformance(lib, directory, recursive, full))
	defer func() { scanErr = batch.publish(lib.ID, scanErr) }()
	var lastProgress Progress
	var report func(Progress)
	if onProgress != nil {
		report = func(progress Progress) {
			lastProgress = progress
			onProgress(progress)
		}
	}
	scanErr = batch.scanDirectory(ctx, lib, directory, recursive, full, allowEmptyRemoval, files, report)
	scanErr = errors.Join(scanErr, batch.flush())
	if scanErr == nil {
		scanErr = ctx.Err()
	}
	if scanErr == nil && report != nil && lastProgress.Phase == PhaseProcess {
		lastProgress.Result, lastProgress.Current = batch.result, ""
		onProgress(lastProgress)
	}
	return batch.result, scanErr
}

// scanDirectory walks one directory, processes source groups, and removes indexed sources absent from a complete inventory.
// ctx controls cancellation, lib identifies the library, directory selects the path, recursive controls traversal, full forces metadata reads, allowEmptyRemoval authorizes an empty root cleanup, files scopes targeted refreshes, and onProgress receives progress and may be nil.
// It returns a walk, processing, or cleanup error.
func (batch *scanBatch) scanDirectory(ctx context.Context, lib store.Library, directory string, recursive, full, allowEmptyRemoval bool, files []string, onProgress func(Progress)) error {
	s, perf, result := batch.store, batch.perf, &batch.result
	failedBefore := result.Failed
	previousWalk, previousCandidates := perf.walk, perf.candidates
	walkStarted := time.Now()
	if err := ctx.Err(); err != nil {
		return err
	}
	libraryRoot := lib.RootForPath(directory)
	if libraryRoot == "" {
		return fmt.Errorf("扫描目录不在媒体库内: %s", directory)
	}
	rootInfo, err := os.Stat(libraryRoot)
	perf.walk = previousWalk + time.Since(walkStarted)
	if err != nil {
		return err
	}
	if !rootInfo.IsDir() {
		return fmt.Errorf("媒体库路径不是目录: %s", libraryRoot)
	}
	groups := make(map[string][]candidate)
	directoryCandidates := make(map[string][]candidate)
	metadataScope := newScanMetadataScope()
	keys := affectedGroupsWithScope(metadataScope, lib, files)
	if len(files) > 0 && len(keys) == 0 {
		return nil
	}
	targeted := len(files) > 0
	lastWalkReport := time.Now()
	reportWalk := func(current string) {
		if onProgress != nil {
			onProgress(Progress{LibraryID: lib.ID, LibraryName: lib.Name, Phase: PhaseWalk, Total: len(groups), Current: current, Result: *result})
		}
	}
	// 遍历一开始先报一次：管理端立刻切到「正在遍历目录」，不用等第一个 500ms 周期。
	reportWalk(directory)
	// The walker receives each path, directory entry, and traversal error. It
	// inventories STRMs without publishing rows and returns traversal or cancellation failures.
	err = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, walkErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if time.Since(lastWalkReport) >= walkProgressInterval {
			lastWalkReport = time.Now()
			perf.walk = previousWalk + time.Since(walkStarted)
			perf.candidates = previousCandidates + len(groups)
			perf.report(PhaseWalk, *result)
			reportWalk(path)
		}
		if walkErr != nil {
			if path == directory && filepath.Clean(directory) != filepath.Clean(libraryRoot) && os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if path == directory && !entry.IsDir() {
			return fmt.Errorf("媒体库根目录无法遍历: %s", path)
		}
		if entry.IsDir() && path != directory && (!recursive || strings.EqualFold(entry.Name(), "extrafanart")) {
			return filepath.SkipDir
		}
		if entry.IsDir() {
			metadataScope.recordWalkedDir(path)
			return nil
		}
		ext := filepath.Ext(path)
		if strings.EqualFold(ext, ".nfo") {
			metadataScope.recordWalkedNFO(path, entry)
			return nil
		}
		if !strings.EqualFold(ext, ".strm") {
			return nil
		}
		base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		candidate := candidate{path: path, base: base, groupKey: groupKey(path)}
		if match := cdPartPattern.FindStringSubmatch(base); match != nil {
			candidate.base = match[1]
			candidate.part = parsePart(match[2])
			candidate.groupKey = filepath.Join(filepath.Dir(path), strings.ToLower(match[1]))
		}
		if candidate.part > 0 {
			groups[candidate.groupKey] = append(groups[candidate.groupKey], candidate)
		} else {
			directory := filepath.Dir(path)
			directoryCandidates[directory] = append(directoryCandidates[directory], candidate)
		}
		return nil
	})
	for _, candidates := range directoryCandidates {
		// Version grouping belongs to movies. Existing episode grouping continues
		// to use the television metadata and per-episode source rows.
		// The comparator receives two candidate indexes and orders their absolute paths.
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].path < candidates[j].path })
		assignAlternateVersionGroups(metadataScope, lib, candidates)
		for _, candidate := range candidates {
			groups[candidate.groupKey] = append(groups[candidate.groupKey], candidate)
		}
	}
	if targeted {
		// Select after grouping so an alternate event includes its anchor and
		// siblings even when their STRM extensions use different letter casing.
		for key, group := range groups {
			selected := keys[key]
			for _, item := range group {
				selected = selected || keys[groupKey(item.path)] || keys[alternateVersionAnchorKey(item.path)]
			}
			if !selected {
				delete(groups, key)
			}
		}
	}
	perf.walk = previousWalk + time.Since(walkStarted)
	perf.candidates = previousCandidates + len(groups)
	if err != nil {
		return err
	}
	var fingerprints map[string]store.ScannedSource
	perf.phase("index")
	stageStarted := time.Now()
	if targeted {
		prefixes := make([]string, 0, len(keys))
		for key := range keys {
			prefixes = append(prefixes, strings.TrimSuffix(key, ".strm"))
		}
		fingerprints, err = s.SourcePrefixScanSources(lib.ID, filepath.Clean(directory), prefixes)
	} else {
		fingerprints, err = s.DirectoryScanSources(lib.ID, filepath.Clean(directory), recursive)
	}
	perf.index += time.Since(stageStarted)
	if err != nil {
		return err
	}
	if targeted {
		for path := range fingerprints {
			if !keys[groupKey(path)] && !keys[alternateVersionAnchorKey(path)] {
				delete(fingerprints, path)
			}
		}
	}
	if !targeted && filepath.Clean(directory) == filepath.Clean(libraryRoot) && len(groups) == 0 && len(fingerprints) > 0 && !allowEmptyRemoval {
		return ErrEmptyScanBlocked
	}
	batch.reachedIndex = true

	if err := ctx.Err(); err != nil {
		return err
	}

	total := len(groups)
	perf.phase(PhaseProcess)
	report := func(done int, current string) {
		if onProgress != nil {
			onProgress(Progress{LibraryID: lib.ID, LibraryName: lib.Name, Phase: PhaseProcess, Total: total, Done: done, Current: current, Result: *result})
		}
	}
	report(0, "")

	paths := make(map[string]struct{})
	protected, err := protectMissingAlternateAnchors(s, lib, fingerprints, groups, paths)
	if err != nil {
		return err
	}
	result.add(protected)
	nfoCache := newScanNFOCache()
	// scanTask represents one primary movie row and any grouped source dependencies.
	type scanTask struct {
		index        int
		groupKey     string
		item         candidate
		parts        []string
		fallbackNFO  string
		versions     []candidate
		versionPaths []string
		// protectedVersions keeps independent legacy rows outside the anchor's content dependencies.
		protectedVersions map[string]bool
		syncVersions      bool
		// preserveMetadataIfPending protects historical user-owned metadata when its NFO is absent.
		preserveMetadataIfPending bool
	}
	// scanTaskResult carries one prepared movie and all source paths protected by the completed scan group.
	type scanTaskResult struct {
		task        scanTask
		entry       store.ScannedMovie
		outcome     Result
		hasEntry    bool
		sourcePaths []string
		sourceTime  time.Duration
		prepareTime time.Duration
		verifyTime  time.Duration
		prepStats   preparationStats
	}
	// processTask prepares task without publishing a partial version group.
	// task identifies its primary and dependencies. The returned result is committed by handleResult.
	processTask := func(task scanTask) scanTaskResult {
		res := scanTaskResult{task: task}
		res.sourcePaths = append(res.sourcePaths, task.item.path)
		for _, sourcePath := range task.versionPaths {
			res.sourcePaths = append(res.sourcePaths, sourcePath)
		}
		started := time.Now()
		before, err := readLibraryMetadataStateInitial(metadataScope, lib, task.item.path, task.fallbackNFO)
		res.sourceTime = time.Since(started)
		if err != nil {
			res.outcome = failedCandidate(lib, task.item.path, "", "读取文件状态", err)
			return res
		}
		previous, exists := fingerprints[task.item.path]
		var alternateVersions []store.AlternateVersion
		incompatible := 0
		if task.syncVersions {
			if len(task.versions) > 0 {
				// 先算分组指纹并复用其中的 STRM 原文：未变更时直接跳过制备，且省去二次读取全部 STRM。
				var raws map[string]string
				before, raws, err = readAlternateGroupStateInitialWithRaw(metadataScope, lib, task.item, task.versions, task.protectedVersions, before)
				if err != nil {
					res.outcome = failedCandidate(lib, task.item.path, "", "校验多版本分组", err)
					return res
				}
				alternateVersions, incompatible, err = alternateVersionsFromRaw(task.versions, task.protectedVersions, raws)
			} else {
				alternateVersions, incompatible, err = readAlternateVersionSources(task.versions, task.protectedVersions)
			}
			if err != nil {
				res.outcome = failedCandidate(lib, task.item.path, "", "读取多版本来源", err)
				return res
			}
		}
		if !full && previous.Fingerprint == before.Fingerprint && slices.Equal(previous.AdditionalParts, task.parts) && slices.Equal(previous.AlternateVersions, alternateVersions) {
			res.outcome.Incompatible = incompatible
			res.outcome.Skipped++
			return res
		}
		started = time.Now()
		entry, outcome := prepareCandidateWithScope(lib, task.item, task.parts, task.fallbackNFO, &res.prepStats, nfoCache, metadataScope)
		res.prepareTime = time.Since(started)
		if outcome.Failed != 0 {
			res.outcome = outcome
			return res
		}
		if task.preserveMetadataIfPending && outcome.Pending > 0 {
			res.outcome.Skipped++
			return res
		}
		if task.syncVersions && exists && outcome.Pending > 0 {
			// An absent NFO cannot replace operator-entered primary metadata.
			// Reuse its actor relations as well while publishing source membership.
			id, readErr := s.MovieIDByPath(task.item.path)
			if readErr != nil {
				res.outcome = failedCandidate(lib, task.item.path, "", "读取手工主版本", readErr)
				return res
			}
			indexed, readErr := s.Movie(id)
			if readErr != nil {
				res.outcome = failedCandidate(lib, task.item.path, "", "读取手工主版本", readErr)
				return res
			}
			if indexed.LibraryID == lib.ID && indexed.Status == "manual" {
				actors, readErr := s.Actors(id)
				if readErr != nil {
					res.outcome = failedCandidate(lib, task.item.path, "", "读取手工主版本演员", readErr)
					return res
				}
				entry.Movie, entry.Actors = indexed, actors
				outcome.Pending--
				outcome.Success++
			}
		}
		if exists {
			outcome.Updated++
		} else {
			outcome.Added++
		}
		if task.syncVersions {
			entry.Movie.AlternateVersions = alternateVersions
			entry.SyncAlternateVersions = true
			entry.AlternateVersionPaths = task.versionPaths
		}
		started = time.Now()
		after, err := readLibraryMetadataStateWithScope(metadataScope, lib, task.item.path, task.fallbackNFO)
		if err == nil && task.syncVersions && len(task.versions) > 0 {
			after, err = readAlternateGroupState(metadataScope, lib, task.item, task.versions, task.protectedVersions, after)
		}
		if task.syncVersions && (err != nil || after.Fingerprint != before.Fingerprint) {
			if err == nil {
				err = errors.New("多版本分组在扫描期间发生变化，保留原索引等待重试")
			}
			res.outcome = failedCandidate(lib, task.item.path, "", "复核多版本分组", err)
			return res
		}
		if err == nil && after.Fingerprint == before.Fingerprint {
			entry.Fingerprint = before.Fingerprint
		}
		outcome.Incompatible += incompatible
		res.verifyTime = time.Since(started)
		res.hasEntry = true
		res.entry = entry
		res.outcome = outcome
		return res
	}
	groupKeys := make([]string, 0, len(groups))
	for key := range groups {
		groupKeys = append(groupKeys, key)
	}
	sort.Strings(groupKeys)
	tasks := make([]scanTask, 0, len(groups))
	groupPending := make(map[string]int, len(groups))
	for _, key := range groupKeys {
		group := groups[key]
		anchorIndex := -1
		for index, item := range group {
			if item.anchor {
				anchorIndex = index
				break
			}
		}
		if anchorIndex >= 0 {
			versions := make([]candidate, 0, len(group)-1)
			versionPaths := make([]string, 0, len(group)-1)
			for index, item := range group {
				if index != anchorIndex && item.versionName != `` {
					versions = append(versions, item)
					versionPaths = append(versionPaths, item.path)
				}
			}
			primary := group[anchorIndex]
			fallbackNFO := filepath.Join(filepath.Dir(primary.path), primary.base+".nfo")
			conflicts, err := s.AlternateVersionConflicts(lib.ID, versionPaths)
			if err != nil {
				return err
			}
			tasks = append(tasks, scanTask{groupKey: key, item: primary, fallbackNFO: fallbackNFO, versions: versions, versionPaths: versionPaths, protectedVersions: conflicts, syncVersions: true})
			groupPending[key]++
			for _, version := range versions {
				if !conflicts[version.path] {
					continue
				}
				id, err := s.MovieIDByPath(version.path)
				if err != nil {
					return err
				}
				movie, err := s.Movie(id)
				if err != nil {
					return err
				}
				// User-owned standalone sources still receive their own metadata
				// refresh. Manual rows retain operator metadata when NFOs are missing.
				if movie.LibraryID == lib.ID && movie.Status != "manual" {
					tasks = append(tasks, scanTask{groupKey: key, item: version, preserveMetadataIfPending: true})
					groupPending[key]++
				}
			}
			continue
		}
		primary, parts, ok := stackedGroup(group)
		if !ok {
			for _, item := range group {
				tasks = append(tasks, scanTask{groupKey: key, item: item})
				groupPending[key]++
			}
		} else {
			partPaths := make([]string, 0, len(parts))
			for _, part := range parts {
				partPaths = append(partPaths, part.path)
			}
			fallbackNFO := filepath.Join(filepath.Dir(primary.path), primary.base+".nfo")
			tasks = append(tasks, scanTask{groupKey: key, item: primary, parts: partPaths, fallbackNFO: fallbackNFO})
			groupPending[key]++
		}
	}
	done := 0
	// handleResult preserves res source dependencies and queues its prepared row.
	// res is one completed task. It returns a batch-write error when publication fails.
	handleResult := func(res scanTaskResult) error {
		for _, sourcePath := range res.sourcePaths {
			paths[sourcePath] = struct{}{}
		}
		perf.source += res.sourceTime
		perf.prepare += res.prepareTime
		perf.verify += res.verifyTime
		perf.preparation.addNFO(res.prepStats.nfo)
		perf.preparation.metadata += res.prepStats.metadata
		perf.processed++
		perf.report(PhaseProcess, *result)

		if res.hasEntry {
			if res.outcome.Added > 0 {
				res.outcome.AddedSources = []AddedSource{{LibraryID: lib.ID, Path: res.task.item.path}}
			}
			if err := batch.add(res.entry, res.outcome); err != nil {
				return err
			}
		} else {
			result.add(res.outcome)
		}

		groupPending[res.task.groupKey]--
		if groupPending[res.task.groupKey] <= 0 {
			done++
			report(done, res.task.groupKey)
		}
		return nil
	}
	if len(tasks) <= 1 {
		for _, task := range tasks {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err := handleResult(processTask(task)); err != nil {
				return err
			}
		}
	} else {
		workers := min(8, max(2, runtime.GOMAXPROCS(0)))
		if workers > len(tasks) {
			workers = len(tasks)
		}
		taskCh := make(chan scanTask, workers*2)
		resCh := make(chan scanTaskResult, workers*2)
		// Bound prepared results while an earlier, slower task is outstanding.
		slots := make(chan struct{}, workers*2)
		workerCtx, stopWorkers := context.WithCancel(ctx)
		// A failed batch must also stop producers and workers. Drain until all
		// goroutines exit before returning or releasing the scan's ownership.
		defer func() {
			stopWorkers()
			for range resCh {
			}
		}()

		var wg sync.WaitGroup
		wg.Add(workers + 1)
		go func() {
			defer wg.Done()
			defer close(taskCh)
			for index, task := range tasks {
				select {
				case slots <- struct{}{}:
				case <-workerCtx.Done():
					return
				}
				task.index = index
				select {
				case taskCh <- task:
				case <-workerCtx.Done():
					return
				}
			}
		}()

		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				for task := range taskCh {
					if workerCtx.Err() != nil {
						return
					}
					res := processTask(task)
					select {
					case resCh <- res:
					case <-workerCtx.Done():
						return
					}
				}
			}()
		}
		go func() {
			wg.Wait()
			close(resCh)
		}()

		pending := make(map[int]scanTaskResult, workers*2)
		next := 0
		for res := range resCh {
			pending[res.task.index] = res
			for {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				res, ready := pending[next]
				if !ready {
					break
				}
				if err := handleResult(res); err != nil {
					return err
				}
				delete(pending, next)
				next++
				<-slots
			}
		}
	}
	if !targeted {
		if err := batch.flush(); err != nil {
			return err
		}
	}
	protectedAlternates, err := protectMissingAlternateRows(s, lib, fingerprints, groups, paths)
	if err != nil {
		return err
	}
	result.add(protectedAlternates)
	// 遍历已经完整，但取消信号可能刚好落在删除阶段之前；此时按索引缺失删除
	// 仍然是安全的，只是没必要在停机/取消路径上继续写库，故直接返回。
	if err := ctx.Err(); err != nil {
		return err
	}

	if result.Failed == failedBefore {
		perf.phase("cleanup")
		var missing []string
		for path := range fingerprints {
			if _, exists := paths[path]; !exists {
				missing = append(missing, path)
			}
		}
		if len(missing) > 0 {
			// Commit replacement sources before dropping their old entries (for
			// example after a CD1 change). Keep deletion scoped to this directory.
			if err := batch.flush(); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			started := time.Now()
			deleted, err := s.DeleteScannedSources(lib.ID, missing)
			perf.cleanup += time.Since(started)
			if err != nil {
				return err
			}
			result.Deleted += deleted
		}
	}
	return nil
}

// RescanOne reindexes one STRM and its CD or same-directory alternate group without reconciling unrelated rows.
// s stores the index, lib owns the source path, and strmPath identifies the changed source.
// It returns group scan counters and any validation, read, or write error.
func RescanOne(s *store.Store, lib store.Library, strmPath string) (Result, error) {
	if !lib.IsDirectory() {
		return Result{}, store.ErrLibraryCapability
	}
	info, err := os.Stat(strmPath)
	if err != nil {
		return Result{}, err
	}
	if info.IsDir() || !strings.EqualFold(filepath.Ext(strmPath), ".strm") {
		return Result{}, errors.New("不是 .strm 文件: " + strmPath)
	}
	result, err := scanDirectory(context.Background(), s, lib, filepath.Dir(strmPath), false, true, false, []string{strmPath}, nil)
	if err != nil {
		return result, err
	}
	if result.Added+result.Updated+result.Deleted == 0 {
		return result, s.BumpVersion(lib.ID)
	}
	return result, nil
}

func stackedGroup(group []candidate) (candidate, []candidate, bool) {
	var primary candidate
	var found bool
	for _, item := range group {
		if item.part == 1 {
			primary, found = item, true
			break
		}
	}
	if !found || len(group) < 2 {
		return candidate{}, nil, false
	}
	sort.Slice(group, func(i, j int) bool { return group[i].part < group[j].part })
	parts := make([]candidate, 0, len(group)-1)
	for _, item := range group {
		if item.path != primary.path {
			parts = append(parts, item)
		}
	}
	return primary, parts, true
}

// alternateVersionName returns a display label for the supported sibling STRM filename forms.
// stem is the sibling filename without its extension and folder is the containing directory name.
// It returns false when the sibling does not use a supported version suffix.
func alternateVersionName(stem, folder string) (string, bool) {
	for _, suffix := range []string{"-C", "-U"} {
		if strings.EqualFold(stem, folder+suffix) {
			return strings.ToUpper(suffix[1:]), true
		}
	}
	if strings.HasPrefix(stem, folder+" - ") {
		label := strings.TrimSpace(stem[len(folder)+3:])
		if label != `` {
			return label, true
		}
	}
	return ``, false
}

// assignAlternateVersionGroups attaches eligible same-directory sibling files to the exact folder-name anchor.
// scope caches television path markers, lib supplies the content type, and items contains non-CD STRMs from one directory.
// It updates movie candidates with shared group keys and display labels while preserving NFO-classified episodes.
func assignAlternateVersionGroups(scope *scanMetadataScope, lib store.Library, items []candidate) {
	if len(items) == 0 {
		return
	}
	folder := filepath.Base(filepath.Dir(items[0].path))
	anchor := -1
	for index := range items {
		if items[index].part == 0 && items[index].base == folder {
			anchor = index
			break
		}
	}
	if anchor < 0 {
		return
	}
	if scope.isTelevisionSource(lib, items[anchor].path) {
		return
	}
	// Only potential version groups need to read primary NFO content during
	// discovery. Single-source directories retain metadata-fingerprint scanning.
	versionIndexes := make([]int, 0, len(items)-1)
	for index := range items {
		if index != anchor {
			if _, ok := alternateVersionName(items[index].base, folder); ok {
				versionIndexes = append(versionIndexes, index)
			}
		}
	}
	if len(versionIndexes) > 0 && alternateVersionHasEpisodeNFO(lib, items[anchor].path) {
		return
	}
	anchorKey := groupKey(items[anchor].path)
	items[anchor].groupKey = anchorKey
	items[anchor].anchor = true
	for _, index := range versionIndexes {
		if scope.isTelevisionSource(lib, items[index].path) || alternateVersionHasEpisodeNFO(lib, items[index].path) {
			continue
		}
		name, _ := alternateVersionName(items[index].base, folder)
		items[index].groupKey = anchorKey
		items[index].versionName = name
	}
}

// readAlternateVersionSources reads eligible siblings and filters records that must remain independent.
// candidates contains the complete alternate inventory and protected identifies legacy rows that stay independent.
// It returns playable source descriptors, the number of non-HTTP eligible siblings, and any content-read error.
func readAlternateVersionSources(candidates []candidate, protected map[string]bool) ([]store.AlternateVersion, int, error) {
	raws := make(map[string]string, len(candidates))
	for _, candidate := range candidates {
		if protected[candidate.path] {
			continue
		}
		raw, err := alternateVersionReadSource(candidate.path)
		if err != nil {
			return nil, 0, fmt.Errorf("读取备选 STRM %s: %w", candidate.path, err)
		}
		raws[candidate.path] = raw
	}
	return alternateVersionsFromRaw(candidates, protected, raws)
}

// alternateVersionsFromRaw 用已读出的 STRM 内容构建备选版本列表与不可直读计数。
// candidates 为备选成员列表，protected 标记保持独立的成员，raws 提供非 protected 成员已读取的内容。
// 返回按名称和路径排序后的版本列表、非 HTTP 成员数量，以及 URL 解析错误。
func alternateVersionsFromRaw(candidates []candidate, protected map[string]bool, raws map[string]string) ([]store.AlternateVersion, int, error) {
	versions := make([]store.AlternateVersion, 0, len(candidates))
	incompatible := 0
	for _, candidate := range candidates {
		if protected[candidate.path] {
			continue
		}
		raw := raws[candidate.path]
		if !ValidHTTP(raw) {
			incompatible++
			continue
		}
		parsed, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			return nil, incompatible, fmt.Errorf("解析备选 STRM 地址 %s: %w", candidate.path, err)
		}
		container := strings.TrimPrefix(strings.ToLower(filepath.Ext(parsed.Path)), ".")
		versions = append(versions, store.AlternateVersion{Name: candidate.versionName, Path: candidate.path, Container: container})
	}
	// The comparator receives two source indexes and orders labels, then paths, for stable API output.
	sort.Slice(versions, func(i, j int) bool {
		if versions[i].Name != versions[j].Name {
			return versions[i].Name < versions[j].Name
		}
		return versions[i].Path < versions[j].Path
	})
	return versions, incompatible, nil
}

// prepareCandidate loads a source's primary NFO and applicable fallbacks, then prepares its indexed movie record.
// lib supplies its metadata scope, item identifies the source, additionalParts lists grouped media parts,
// fallbackNFO is the optional CD-group NFO path, and timing receives read and preparation durations when non-nil.
// It returns the prepared record and scan outcome, preserving the first metadata error if later fallbacks are missing.
func prepareCandidate(lib store.Library, item candidate, additionalParts []string, fallbackNFO string, timing *preparationStats) (store.ScannedMovie, Result) {
	return prepareCandidateWithCache(lib, item, additionalParts, fallbackNFO, timing, nil)
}

func prepareCandidateWithCache(lib store.Library, item candidate, additionalParts []string, fallbackNFO string, timing *preparationStats, nfoCache *scanNFOCache) (store.ScannedMovie, Result) {
	return prepareCandidateWithScope(lib, item, additionalParts, fallbackNFO, timing, nfoCache, nil)
}

func prepareCandidateWithScope(lib store.Library, item candidate, additionalParts []string, fallbackNFO string, timing *preparationStats, nfoCache *scanNFOCache, metadataScope *scanMetadataScope) (store.ScannedMovie, Result) {
	result := Result{}
	movie := store.Movie{LibraryID: lib.ID, SourcePath: item.path, OutputDir: filepath.Dir(item.path), Status: "pending", AdditionalParts: additionalParts}
	var actors []store.ActorRef
	primaryNFOPath := strings.TrimSuffix(item.path, filepath.Ext(item.path)) + ".nfo"
	// readNFO loads one bounded NFO file and records parse/read timing when requested.
	// Only shared metadata dependencies use the scan cache. Primary NFOs are
	// unique to a source and are released after the candidate is prepared.
	readNFO := func(path string, cacheable bool) (nfo.MovieMeta, error) {
		var meta nfo.MovieMeta
		var err error
		if nfoCache != nil && cacheable {
			var stats nfo.ReadStats
			meta, stats, err = nfoCache.read(path)
			if timing != nil {
				timing.addNFO(stats)
			}
		} else if timing == nil {
			meta, err = nfo.Read(path)
		} else {
			var stats nfo.ReadStats
			meta, stats, err = nfo.ReadWithStats(path)
			timing.addNFO(stats)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			err = &fs.PathError{Op: "读取或解析 NFO", Path: path, Err: err}
		}
		return meta, err
	}
	meta := nfo.MovieMeta{}
	var nfoErr error
	var selectedNFOPath string
	var firstMissingPath string
	var firstMissingErr error
	for index, path := range append([]string{primaryNFOPath}, metadataFallbackNFOsWithScope(metadataScope, lib, item.path, fallbackNFO)...) {
		candidateMeta, err := readNFO(path, index > 0)
		if err == nil {
			meta, selectedNFOPath = candidateMeta, path
			nfoErr = nil
			break
		}
		if errors.Is(err, fs.ErrNotExist) {
			if firstMissingErr == nil {
				firstMissingPath, firstMissingErr = path, err
			}
			continue
		}
		if nfoErr == nil {
			selectedNFOPath, nfoErr = path, err
		}
	}
	if selectedNFOPath == "" {
		if nfoErr == nil {
			selectedNFOPath, nfoErr = firstMissingPath, firstMissingErr
		}
	}
	nfoPath := selectedNFOPath
	switch {
	case nfoErr == nil:
		metadataStarted := time.Now()
		sourceURL, sourceHash, sourceErr := ReadSourceWithHash(item.path)
		if sourceErr != nil {
			// Metadata can still be indexed when the source temporarily becomes
			// unreadable. applyMeta skips source validation for this one pass,
			// preserving the existing retry behavior of the scanner.
			sourceURL, sourceHash = "", ""
		}
		applyMeta(&movie, meta, nfoPath, sourceURL, sourceHash)
		if err := applyTelevisionWithScope(&movie, meta, lib, func(path string) (nfo.MovieMeta, error) {
			return readNFO(path, true)
		}, metadataScope); err != nil {
			return store.ScannedMovie{}, failedCandidate(lib, item.path, nfoPath, "校验媒体元数据", err)
		}
		// NFO 的 <actor><thumb> 是头像真源：一并带进索引，删库重建后仍可恢复。
		for _, actor := range meta.Actors {
			actors = append(actors, store.ActorRef{Name: actor.Name, AvatarURL: strings.TrimSpace(actor.Thumb)})
		}
		if timing != nil {
			timing.metadata += time.Since(metadataStarted)
		}
		result.Success++
	case errors.Is(nfoErr, fs.ErrNotExist):
		// 没有 NFO 文件＝待补录：保留 pending 状态等刮削补齐标题等元数据。
		result.Pending++
	default:
		// NFO 存在但读不了或 XML 非法：不能当成「待补录」——那会用空标题覆盖
		// 已经入库的好元数据，并写入本轮指纹让后续扫描直接跳过（影片就此隐没）。
		// 这里保留旧索引、记下具体错误，且不写指纹，下一轮仍会重试；
		// NFO 被修好（刮削重写）后自然恢复为 success。
		return store.ScannedMovie{}, failedCandidate(lib, item.path, nfoPath, "读取或解析 NFO", nfoErr)
	}
	return store.ScannedMovie{Movie: movie, Actors: actors}, result
}

// applyMeta copies NFO metadata into movie and invalidates stale technical
// stream details when the current STRM content fingerprint no longer matches.
// movie receives the indexed metadata, meta is the parsed NFO, nfoPath is its
// source path, and sourceURL/sourceHash identify the current STRM content.
func applyMeta(movie *store.Movie, meta nfo.MovieMeta, nfoPath, sourceURL, sourceHash string) {
	movie.Status, movie.NFOPath = "success", nfoPath
	movie.Number, movie.Title, movie.OriginalTitle, movie.Plot = meta.Number, meta.Title, meta.OriginalTitle, meta.Plot
	movie.Year, movie.Premiere, movie.Rating = meta.Year, firstNonEmpty(meta.Premiered, meta.ReleaseDate), meta.Rating
	movie.Director, movie.Series, movie.Maker, movie.Label = meta.Director, meta.Series, meta.Maker, meta.Label
	movie.Collection, movie.OfficialRating, movie.SortName = meta.Collection(), meta.Mpaa, meta.SortTitle
	movie.Taglines, movie.ProviderID = meta.TaglineList(), meta.ProviderID()
	if meta.FileInfo != nil && (sourceURL != "" || sourceHash != "") && !meta.FileInfo.MatchesSource(sourceURL, sourceHash) {
		meta.FileInfo = nil
	}
	movie.Genres, movie.Tags, movie.Studios, movie.RuntimeSeconds = meta.Genres, meta.Tags, meta.Studios, meta.RuntimeSeconds()
	movie.TrailerURL, movie.CoverURL = meta.TrailerURL(), meta.CoverURL()
}

func parsePart(raw string) int {
	var value int
	for _, digit := range raw {
		value = value*10 + int(digit-'0')
	}
	return value
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

// ReadSource reads the first URL line from a bounded STRM file.
// path identifies the local STRM file. The method preserves the scanner's
// historical one-line parsing behavior while rejecting oversized or special files.
func ReadSource(path string) (string, error) {
	url, _, err := ReadSourceWithHash(path)
	return url, err
}

func ValidHTTP(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// SourceStat 返回 strm 源文件的大小与修改时间；文件不可读（外部库被移动/删除）时
// 返回零值，让索引里的元数据仍可更新而不至于 panic。
func SourceStat(path string) (int64, time.Time) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, time.Time{}
	}
	return info.Size(), info.ModTime()
}
