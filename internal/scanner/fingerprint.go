package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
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
	payload, err := json.Marshal(stamps)
	if err != nil {
		return metadataState{}, err
	}
	digest := sha256.Sum256(payload)
	return metadataState{Fingerprint: "nfo-v3:" + hex.EncodeToString(digest[:])}, nil
}
