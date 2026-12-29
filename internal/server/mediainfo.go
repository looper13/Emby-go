package server

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"emby-go/internal/probe"
	"emby-go/internal/regularfile"
	"emby-go/internal/scanner"
)

// mediainfo.json：.strm 同目录下的探测缓存，保存 ffprobe 的原始 JSON。
//
// 为什么要这个文件（而不是只看 NFO）：
//  1. 「是否已探测」需要一个确定判据。看 NFO 有没有 <streamdetails> 不可靠——
//     刮削器也会写 streamdetails（且常不完整：缺位深/色彩特性/体积），
//     按有无判定会把该补齐的条目永久跳过。
//  2. 原始输出完整保留。NFO 只承载映射后的子集（丢掉 TimeBase/Chapters/color_range 等），
//     有了原始数据，将来新增字段可直接在本地回填，不必为补一个字段重新联网探测
//     （远程直链单条要 20-30 秒）。
const (
	mediaInfoName       = "mediainfo.json"
	mediaInfoNameSuffix = ".mediainfo.json"
	// maxMediaInfoSize bounds one JSON sidecar read from an untrusted media path.
	maxMediaInfoSize = 8 << 20
)

// mediaInfoFile mediainfo.json 的结构：探测元信息 + ffprobe 原始输出。
type mediaInfoFile struct {
	ProbeVersion int             `json:"probe_version"`         // 写入时的探测版本，用于版本升级判定
	ProbedAt     string          `json:"probed_at"`             // 探测时间（UTC RFC3339）
	Source       string          `json:"source,omitempty"`      // 旧缓存按直链匹配
	SourceHash   string          `json:"source_hash,omitempty"` // STRM 内容 SHA-256
	MediaFile    string          `json:"media_file"`            // 媒体文件名，供人工核对归属
	FFProbe      json.RawMessage `json:"ffprobe"`               // ffprobe 原始输出
}

// mediaInfoPath 返回 .strm 对应的 mediainfo.json 路径。
//
// 同目录只有一个 .strm 时用固定的 mediainfo.json（即期望的库布局：一片一目录）；
// 同目录存在多个 .strm（CD1/CD2 或多片共用目录）时改用 <basename>.mediainfo.json，
// 避免它们互相覆盖——固定的单一文件名在这种情况下会持续互相冲掉、导致每次都重探。
func mediaInfoPath(strmPath string) string {
	entries, err := os.ReadDir(filepath.Dir(strmPath))
	if err != nil {
		return filepath.Join(filepath.Dir(strmPath), mediaInfoName)
	}
	return mediaInfoPathFromEntries(strmPath, entries)
}

// mediaInfoPathFromEntries 复用已读取的目录项选择 mediainfo.json 文件名，避免重复 ReadDir。
// strmPath 为 STRM 路径，entries 为同目录列表；返回应使用的 sidecar 完整路径。
func mediaInfoPathFromEntries(strmPath string, entries []os.DirEntry) string {
	dir := filepath.Dir(strmPath)
	strmCount := 0
	for _, entry := range entries {
		if !entry.IsDir() && strings.EqualFold(filepath.Ext(entry.Name()), ".strm") {
			strmCount++
		}
	}
	if strmCount <= 1 {
		return filepath.Join(dir, mediaInfoName)
	}
	base := strings.TrimSuffix(filepath.Base(strmPath), filepath.Ext(strmPath))
	return filepath.Join(dir, base+mediaInfoNameSuffix)
}

// mediainfo 解析缓存：按 sidecar 路径 + mtime + size 复用 JSON 反序列化结果，
// 按 ffprobe 原始字节 SHA-256 复用 probe.Parse 结果。进程内最多各保留 512 条，
// 由互斥锁保护并发读写；文件或 STRM 哈希变化通过元数据/内容校验立即失效。
const mediaInfoParseCacheMax = 512

type mediaInfoSidecarEntry struct {
	size     int64
	mtime    int64
	file     mediaInfoFile
	expireAt time.Time
}

var mediaInfoCaches = struct {
	sync.Mutex
	sidecars map[string]mediaInfoSidecarEntry
	probes   map[string]cachedProbeInfo
}{sidecars: make(map[string]mediaInfoSidecarEntry), probes: make(map[string]cachedProbeInfo)}

type cachedProbeInfo struct {
	info     probe.Info
	err      error
	expireAt time.Time
}

// mediaInfoMatchesSource 校验已解析的 sidecar 是否属于当前 STRM 源。
// file 为候选缓存，source 与 hash 为当前 STRM 的直链和内容哈希；返回是否匹配。
func mediaInfoMatchesSource(file mediaInfoFile, source, hash string) bool {
	if len(file.FFProbe) == 0 {
		return false
	}
	if file.SourceHash != "" {
		return hash != "" && file.SourceHash == hash
	}
	return file.Source != "" && file.Source == source
}

// loadMediaInfo 读取并校验缓存。任一条件不满足即返回 false（调用方会重新探测）：
//   - 文件不存在、不是普通文件、超限或读不动 —— 没有缓存
//   - JSON 解析失败或 ffprobe 段为空 —— 缓存损坏
//   - STRM 内容哈希不一致，或旧缓存的直链与当前 .strm 不一致 —— 源已更换，旧参数不再适用
//
// 不在此处比较 ProbeVersion：版本判定留给调用方，便于区分「跳过」与「可本地升级」。
// 并发安全；返回的 FFProbe 字节切片为只读共享，调用方不得修改。
func loadMediaInfo(strmPath, source string, sourceHash ...string) (mediaInfoFile, bool) {
	hash := ""
	if len(sourceHash) > 0 {
		hash = sourceHash[0]
	} else {
		currentURL, currentHash, err := scanner.ReadSourceWithHash(strmPath)
		if err != nil {
			return mediaInfoFile{}, false
		}
		source, hash = currentURL, currentHash
	}
	sidecarPath := mediaInfoPath(strmPath)
	if stat, err := os.Stat(sidecarPath); err == nil && stat.Mode().IsRegular() && stat.Size() <= maxMediaInfoSize {
		mtime, size := stat.ModTime().UnixNano(), stat.Size()
		mediaInfoCaches.Lock()
		cached, hit := mediaInfoCaches.sidecars[sidecarPath]
		mediaInfoCaches.Unlock()
		if hit && cached.mtime == mtime && cached.size == size && mediaInfoMatchesSource(cached.file, source, hash) {
			return cached.file, true
		}
	}
	sidecar, err := regularfile.Open(sidecarPath)
	if err != nil {
		return mediaInfoFile{}, false
	}
	defer sidecar.Close()
	raw, err := io.ReadAll(io.LimitReader(sidecar, maxMediaInfoSize+1))
	if err != nil || len(raw) > maxMediaInfoSize {
		return mediaInfoFile{}, false
	}
	var file mediaInfoFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return mediaInfoFile{}, false
	}
	if !mediaInfoMatchesSource(file, source, hash) {
		return mediaInfoFile{}, false
	}
	// 以读取完成后的最终 stat 记录 mtime/size，避免读写并发期间覆盖旧版本键。
	if stat, err := os.Stat(sidecarPath); err == nil && stat.Size() == int64(len(raw)) {
		mediaInfoCaches.Lock()
		if len(mediaInfoCaches.sidecars) >= mediaInfoParseCacheMax*2 {
			now := time.Now()
			for key, entry := range mediaInfoCaches.sidecars {
				if now.After(entry.expireAt) {
					delete(mediaInfoCaches.sidecars, key)
				}
			}
			for key := range mediaInfoCaches.sidecars {
				if len(mediaInfoCaches.sidecars) < mediaInfoParseCacheMax {
					break
				}
				delete(mediaInfoCaches.sidecars, key)
			}
		}
		mediaInfoCaches.sidecars[sidecarPath] = mediaInfoSidecarEntry{
			size: stat.Size(), mtime: stat.ModTime().UnixNano(), file: file, expireAt: time.Now().Add(10 * time.Minute),
		}
		mediaInfoCaches.Unlock()
	}
	return file, true
}

// saveMediaInfo 原子写入缓存（先写临时文件再改名，避免中途失败留半截 JSON）。
// 使用紧凑 JSON，减少缓存文件体积；旧缩进缓存仍可正常读取。
func saveMediaInfo(strmPath, source string, raw []byte, sourceHash ...string) error {
	file := mediaInfoFile{
		ProbeVersion: probeVersion,
		ProbedAt:     time.Now().UTC().Format(time.RFC3339),
		Source:       source,
		MediaFile:    mediaBaseName(source),
		FFProbe:      json.RawMessage(raw),
	}
	if len(sourceHash) > 0 && sourceHash[0] != "" {
		file.SourceHash = sourceHash[0]
	}
	encoded, err := json.Marshal(file)
	if err != nil {
		return err
	}
	path := mediaInfoPath(strmPath)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// mediaBaseName 取直链末尾的文件名，仅用于人工核对缓存归属。
func mediaBaseName(source string) string {
	parsed, err := url.Parse(strings.TrimSpace(source))
	if err == nil && parsed.Path != "" {
		return path.Base(parsed.Path)
	}
	trimmed := strings.TrimRight(strings.TrimSpace(source), "/")
	return path.Base(strings.ReplaceAll(trimmed, "\\", "/"))
}

// readMediaInfoFile 读取缓存并按当前 STRM 内容校验来源。
// 供按 .strm 路径展示媒体信息的只读场景使用，避免换源后继续展示旧技术参数。
func readMediaInfoFile(strmPath string) (mediaInfoFile, bool) {
	source, hash, err := scanner.ReadSourceWithHash(strmPath)
	if err != nil {
		return mediaInfoFile{}, false
	}
	return loadMediaInfo(strmPath, source, hash)
}

// removeMediaInfo 删除缓存；源文件已消失时清理陈旧缓存用。
func removeMediaInfo(strmPath string) {
	if err := os.Remove(mediaInfoPath(strmPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
}

// infoFromMediaInfo 用缓存的原始输出重新解析出探测结果（不联网）。
// file 提供原始 ffprobe JSON；相同内容命中进程内缓存（有界 512 条，10 分钟兜底过期），
// 返回的 probe.Info 为只读共享，调用方不得修改其字段或切片。
func infoFromMediaInfo(file mediaInfoFile) (probe.Info, error) {
	sum := sha256.Sum256(file.FFProbe)
	key := string(sum[:])
	now := time.Now()
	mediaInfoCaches.Lock()
	if cached, ok := mediaInfoCaches.probes[key]; ok && now.Before(cached.expireAt) {
		mediaInfoCaches.Unlock()
		return cached.info, cached.err
	}
	mediaInfoCaches.Unlock()

	info, err := probe.Parse(file.FFProbe)
	mediaInfoCaches.Lock()
	if len(mediaInfoCaches.probes) >= mediaInfoParseCacheMax {
		for k, entry := range mediaInfoCaches.probes {
			if now.After(entry.expireAt) {
				delete(mediaInfoCaches.probes, k)
			}
		}
		for k := range mediaInfoCaches.probes {
			if len(mediaInfoCaches.probes) < mediaInfoParseCacheMax {
				break
			}
			delete(mediaInfoCaches.probes, k)
		}
	}
	mediaInfoCaches.probes[key] = cachedProbeInfo{info: info, err: err, expireAt: now.Add(10 * time.Minute)}
	mediaInfoCaches.Unlock()
	if err != nil {
		return probe.Info{}, err
	}
	return info, nil
}
