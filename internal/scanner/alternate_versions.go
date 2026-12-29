package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"emby-go/internal/nfo"
	"emby-go/internal/store"
)

// alternateVersionReadSource reads STRM content for group validation and can be replaced by scanner regression tests.
var alternateVersionReadSource = ReadSource

// alternateVersionHasEpisodeNFO detects television metadata before movie-version candidates are combined.
// lib controls whether episode metadata is supported and source identifies the candidate STRM.
// It returns true for a valid single-episode NFO. Preparation retains ownership of malformed NFO errors.
func alternateVersionHasEpisodeNFO(lib store.Library, source string) bool {
	if lib.Type != store.LibraryMixed {
		return false
	}
	meta, err := nfo.Read(strings.TrimSuffix(source, filepath.Ext(source)) + ".nfo")
	return err == nil && (strings.EqualFold(meta.Root, "episodedetails") || meta.Season != nil || meta.Episode != nil)
}

// readAlternateGroupState fingerprints a movie anchor and its eligible version dependencies.
// scope caches metadata classification, lib bounds the media roots, primary identifies the anchor,
// versions contains its discovered siblings, protected identifies independent rows, and state is the primary metadata fingerprint.
// It returns a content-aware fingerprint or an error when the anchor is unplayable or the inventory changes.
func readAlternateGroupState(scope *scanMetadataScope, lib store.Library, primary candidate, versions []candidate, protected map[string]bool, state metadataState) (metadataState, error) {
	result, _, err := readAlternateGroupStateInternal(scope, false, lib, primary, versions, protected, state)
	return result, err
}

// readAlternateGroupStateInitial 与 readAlternateGroupState 相同，但 NFO 状态优先复用 WalkDir 初始缓存。
// 参数含义同 readAlternateGroupState；返回分组指纹或一致性校验错误。
func readAlternateGroupStateInitial(scope *scanMetadataScope, lib store.Library, primary candidate, versions []candidate, protected map[string]bool, state metadataState) (metadataState, error) {
	result, _, err := readAlternateGroupStateInternal(scope, true, lib, primary, versions, protected, state)
	return result, err
}

// readAlternateGroupStateInitialWithRaw 计算初始分组指纹，并一并返回本次读取到的各成员 STRM 原文。
// 参数同 readAlternateGroupState；返回分组指纹、按路径索引的 STRM 原文 map（protected 成员不读取也不入 map），
// 供调用方直接推导 AlternateVersions 而无需二次读取 STRM。并发安全（raws 每次调用独立分配）。
func readAlternateGroupStateInitialWithRaw(scope *scanMetadataScope, lib store.Library, primary candidate, versions []candidate, protected map[string]bool, state metadataState) (metadataState, map[string]string, error) {
	return readAlternateGroupStateInternal(scope, true, lib, primary, versions, protected, state)
}

// readAlternateGroupStateInternal 读取多版本分组的初始元数据状态。
// useInitialCache 为 true 时复用 scope 内的缓存避免重复读取目录清单；其余参数定义主文件、候选版本与受保护文件集合。
// 返回元数据状态、已读取的 STRM 原文映射（供调用方复用避免二次读盘）及错误。
func readAlternateGroupStateInternal(scope *scanMetadataScope, useInitialCache bool, lib store.Library, primary candidate, versions []candidate, protected map[string]bool, state metadataState) (metadataState, map[string]string, error) {
	paths := make([]string, 0, len(versions))
	for _, version := range versions {
		paths = append(paths, version.path)
	}
	current, err := alternateVersionInventory(scope, lib, primary.path, protected)
	if err != nil {
		return metadataState{}, nil, err
	}
	sort.Strings(paths)
	if !slices.Equal(paths, current) {
		return metadataState{}, nil, errors.New("多版本来源清单在扫描期间发生变化，保留原索引等待重试")
	}
	hash := sha256.New()
	fmt.Fprintln(hash, state.Fingerprint)
	raws := make(map[string]string, len(versions)+1)
	for _, source := range append([]candidate{primary}, versions...) {
		if protected[source.path] {
			// Retain protected membership in the fingerprint without making its
			// contents or metadata dependencies part of the primary refresh.
			fmt.Fprintln(hash, source.path, source.versionName, "independent")
			continue
		}
		raw, err := alternateVersionReadSource(source.path)
		if err != nil {
			return metadataState{}, nil, fmt.Errorf("读取多版本来源 %s: %w", source.path, err)
		}
		raws[source.path] = raw
		if source.path == primary.path && !ValidHTTP(raw) {
			return metadataState{}, nil, fmt.Errorf("主版本来源不是有效的 HTTP 地址，保留原索引: %s", primary.path)
		}
		var metadata metadataState
		if useInitialCache {
			metadata, err = readLibraryMetadataStateInitial(scope, lib, source.path, "")
		} else {
			metadata, err = readLibraryMetadataStateWithScope(scope, lib, source.path, "")
		}
		if err != nil {
			return metadataState{}, nil, err
		}
		// Include the complete STRM target so equal-container URL edits publish
		// fresh index and response versions without changing MediaSource identity.
		fmt.Fprintln(hash, source.path, source.versionName, raw, metadata.Fingerprint)
	}
	current, err = alternateVersionInventory(scope, lib, primary.path, protected)
	if err != nil {
		return metadataState{}, nil, err
	}
	if !slices.Equal(paths, current) {
		return metadataState{}, nil, errors.New("多版本来源清单在读取期间发生变化，保留原索引等待重试")
	}
	return metadataState{Fingerprint: "versions-v1:" + hex.EncodeToString(hash.Sum(nil))}, raws, nil
}

// alternateVersionInventory lists eligible non-CD siblings of an existing movie anchor.
// scope caches television path markers, lib supplies the content type, anchor is its absolute STRM path, and protected lists independent group members.
// It returns sorted movie candidate paths or a directory-read error.
func alternateVersionInventory(scope *scanMetadataScope, lib store.Library, anchor string, protected map[string]bool) ([]string, error) {
	directory := filepath.Dir(anchor)
	folder := filepath.Base(directory)
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".strm") {
			continue
		}
		stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if cdPartPattern.MatchString(stem) {
			continue
		}
		if _, ok := alternateVersionName(stem, folder); ok {
			path := filepath.Join(directory, entry.Name())
			if protected[path] || (!scope.isTelevisionSource(lib, path) && !alternateVersionHasEpisodeNFO(lib, path)) {
				paths = append(paths, path)
			}
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// protectMissingAlternateAnchors retains missing version anchors whose indexed rows own user or manual data.
// database provides conflict checks, lib owns fingerprints, groups is the discovered task inventory,
// and paths receives every protected source. The function removes protected tasks and returns diagnostics or a store error.
func protectMissingAlternateAnchors(database *store.Store, lib store.Library, fingerprints map[string]store.ScannedSource, groups map[string][]candidate, paths map[string]struct{}) (Result, error) {
	missing := make([]string, 0)
	for path, source := range fingerprints {
		if len(source.AlternateVersions) == 0 {
			continue
		}
		if _, err := os.Stat(path); os.IsNotExist(err) {
			missing = append(missing, path)
		} else if err != nil {
			return Result{}, err
		}
	}
	if len(missing) == 0 {
		return Result{}, nil
	}
	conflicts, err := database.AlternateVersionConflicts(lib.ID, missing)
	if err != nil {
		return Result{}, err
	}
	result := Result{}
	for _, anchor := range missing {
		if !conflicts[anchor] {
			continue
		}
		paths[anchor] = struct{}{}
		for _, version := range fingerprints[anchor].AlternateVersions {
			paths[version.Path] = struct{}{}
		}
		anchorKey := groupKey(anchor)
		for key, group := range groups {
			if len(group) == 0 || alternateVersionAnchorKey(group[0].path) != anchorKey {
				continue
			}
			for _, source := range group {
				paths[source.path] = struct{}{}
			}
			delete(groups, key)
		}
		err := fmt.Errorf("多版本主来源已移除，但索引包含人工信息或用户数据，保留原分组: %s", anchor)
		result.add(failedCandidate(lib, anchor, anchor, "核对多版本主来源", err))
	}
	return result, nil
}

// protectMissingAlternateRows keeps deleted alternate file rows that still carry user or manual data.
// database provides ownership checks, lib identifies the source owner, fingerprints lists indexed rows,
// groups contains current movie anchor groups, and paths contains every discovered member.
// It returns scan diagnostics or a store query error.
func protectMissingAlternateRows(database *store.Store, lib store.Library, fingerprints map[string]store.ScannedSource, groups map[string][]candidate, paths map[string]struct{}) (Result, error) {
	anchors := make(map[string]bool)
	for key, group := range groups {
		for _, source := range group {
			if source.anchor {
				anchors[key] = true
				break
			}
		}
	}
	var missing []string
	for path := range fingerprints {
		anchorKey := alternateVersionAnchorKey(path)
		if _, present := paths[path]; present || !anchors[anchorKey] || groupKey(path) == anchorKey {
			continue
		}
		if _, err := os.Stat(path); os.IsNotExist(err) {
			missing = append(missing, path)
		} else if err != nil {
			return Result{}, err
		}
	}
	if len(missing) == 0 {
		return Result{}, nil
	}
	conflicts, err := database.AlternateVersionConflicts(lib.ID, missing)
	if err != nil {
		return Result{}, err
	}
	result := Result{}
	for _, path := range missing {
		if !conflicts[path] {
			continue
		}
		paths[path] = struct{}{}
		err := fmt.Errorf("备选 STRM 已移除，但索引包含人工信息或用户数据，保留原行: %s", path)
		result.add(failedCandidate(lib, path, path, "核对备选来源", err))
	}
	return result, nil
}
