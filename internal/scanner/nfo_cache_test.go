package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestScanNFOCacheSharesReadsAndRefreshesChangedFallback(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "movie.nfo")
	if err := os.WriteFile(path, []byte("<movie><title>First</title></movie>"), 0644); err != nil {
		t.Fatal(err)
	}

	cache := newScanNFOCache()
	first, stats, err := cache.read(path)
	if err != nil || first.Title != "First" || stats.Reads != 1 || stats.Parses != 1 {
		t.Fatalf("initial read = %+v, stats=%+v, err=%v", first, stats, err)
	}
	second, stats, err := cache.read(path)
	if err != nil || second.Title != "First" || stats.Reads != 0 || stats.Parses != 0 {
		t.Fatalf("cached read = %+v, stats=%+v, err=%v", second, stats, err)
	}

	if err := os.WriteFile(path, []byte("<movie><title>Second</title></movie>"), 0644); err != nil {
		t.Fatal(err)
	}
	third, stats, err := cache.read(path)
	if err != nil || third.Title != "Second" || stats.Reads != 1 || stats.Parses != 1 {
		t.Fatalf("changed read = %+v, stats=%+v, err=%v", third, stats, err)
	}
}

func TestScanSharesDirectoryFallbackNFO(t *testing.T) {
	output := capturePerformanceLogs(t)
	root := t.TempDir()
	const sources = 8
	metadata := "<movie><title>Shared fallback</title></movie>"
	for index := 0; index < sources; index++ {
		name := fmt.Sprintf("movie-%02d", index)
		writeScanFile(t, root, name+".strm", "https://media.test/movie.mp4")
	}
	writeScanFile(t, root, "movie.nfo", metadata)

	database, library := scanLibrary(t, root)
	result, err := Scan(context.Background(), database, library)
	if err != nil || result.Success != sources {
		t.Fatalf("shared fallback scan = %+v, err=%v", result, err)
	}
	records := performanceRecords(t, output, "扫描性能汇总")
	if len(records) != 1 {
		t.Fatalf("missing scan summary: %s", output)
	}
	if records[0]["nfo_reads"] != float64(sources+1) || records[0]["nfo_parses"] != float64(1) {
		t.Fatalf("shared fallback was reread: %v", records[0])
	}
}
