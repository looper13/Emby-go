package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
)

type fileStamp struct {
	Path     string
	Size     int64
	Modified int64
	Mode     os.FileMode
	Missing  bool
}

type metadataState struct{ Fingerprint string }

// Source files are enumerated for membership only. A metadata fingerprint
// depends on the primary NFO and all applicable fallback metadata files, including absence.
var metadataStat = os.Stat

// metadataLiveStatCalls counts live metadataStat invocations for tests verifying WalkDir stamp reuse.
var metadataLiveStatCalls atomic.Int64

func isDefaultMetadataStat() bool {
	return metadataStat != nil && reflect.ValueOf(metadataStat).Pointer() == reflect.ValueOf(os.Stat).Pointer()
}

// readMetadataState fingerprints the source's primary NFO and supplied metadata dependencies.
// Missing dependencies are included so creating one invalidates the previous state.
func readMetadataState(source, fallbackNFO string, dependencies ...string) (metadataState, error) {
	return readMetadataStateWithScope(nil, false, source, fallbackNFO, dependencies...)
}

// readMetadataStateWithScope 计算源文件主 NFO、回退 NFO 与额外依赖的状态指纹。
// scope 提供 WalkDir 阶段已采集的初始文件属性缓存，useInitialCache 控制是否优先使用缓存，
// source 为 STRM 路径，fallbackNFO 为主回退 NFO 路径，dependencies 为其他元数据依赖路径。
// 返回包含 nfo-v3 前缀指纹的 metadataState；stat 失败（非不存在）时返回错误。
func readMetadataStateWithScope(scope *scanMetadataScope, useInitialCache bool, source, fallbackNFO string, dependencies ...string) (metadataState, error) {
	primary := strings.TrimSuffix(source, filepath.Ext(source)) + ".nfo"
	paths := []string{primary}
	if fallbackNFO != "" && fallbackNFO != primary {
		paths = append(paths, fallbackNFO)
	}
	paths = append(paths, dependencies...)
	sort.Strings(paths)
	stamps := make([]fileStamp, 0, len(paths))
	for _, path := range paths {
		if useInitialCache {
			if cached, ok := scope.initialNFOStamp(path); ok {
				stamps = append(stamps, cached)
				continue
			}
		}
		stamp := fileStamp{Path: path}
		metadataLiveStatCalls.Add(1)
		info, err := metadataStat(path)
		if os.IsNotExist(err) {
			stamp.Missing = true
		} else if err != nil {
			return metadataState{}, err
		} else {
			stamp.Size, stamp.Modified, stamp.Mode = info.Size(), info.ModTime().UnixNano(), info.Mode()
		}
		stamps = append(stamps, stamp)
	}
	payload := appendFileStampsJSON(make([]byte, 0, len(stamps)*96), stamps)
	digest := sha256.Sum256(payload)
	return metadataState{Fingerprint: "nfo-v3:" + hex.EncodeToString(digest[:])}, nil
}

// appendFileStampsJSON 直接写入与 json.Marshal([]fileStamp) 完全相同的 JSON 字节，
// 避免每次指纹计算都通过反射走编码器；字段标签和转义规则严格对齐 encoding/json。
// dst 为目标缓冲，stamps 为待序列化的文件状态列表；返回追加后的字节切片。
func appendFileStampsJSON(dst []byte, stamps []fileStamp) []byte {
	dst = append(dst, '[')
	for i, stamp := range stamps {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, `{"Path":`...)
		dst = appendJSONStringBytes(dst, stamp.Path)
		dst = append(dst, `,"Size":`...)
		dst = strconv.AppendInt(dst, stamp.Size, 10)
		dst = append(dst, `,"Modified":`...)
		dst = strconv.AppendInt(dst, stamp.Modified, 10)
		dst = append(dst, `,"Mode":`...)
		dst = strconv.AppendUint(dst, uint64(stamp.Mode), 10)
		dst = append(dst, `,"Missing":`...)
		dst = strconv.AppendBool(dst, stamp.Missing)
		dst = append(dst, '}')
	}
	dst = append(dst, ']')
	return dst
}

// appendJSONStringBytes 追加与 json.Marshal(string) 字节完全一致的字符串字面量。
// 安全 ASCII 快速路径直接在栈/切片缓冲上追加，其余情况回退 encoding/json 以保证字节级兼容。
// dst 为目标缓冲，value 为原始字符串；返回追加后的字节切片。
func appendJSONStringBytes(dst []byte, value string) []byte {
	safe := true
	for i := 0; i < len(value); i++ {
		c := value[i]
		// encoding/json 默认对 <、>、&、控制字符、HTML/引号反斜杠及非 ASCII 字符做转义。
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			safe = false
			break
		}
	}
	if safe {
		dst = append(dst, '"')
		dst = append(dst, value...)
		dst = append(dst, '"')
		return dst
	}
	encoded, _ := json.Marshal(value)
	return append(dst, encoded...)
}
