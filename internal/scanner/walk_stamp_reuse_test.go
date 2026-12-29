package scanner

import (
	"context"
	"path/filepath"
	"testing"

	"emby-go/internal/store"
)

// TestIncrementalScanReusesWalkedNFOStampsAndVerifiesChangedItems verifies that
// unchanged movies and TV episodes reuse WalkDir DirEntry metadata with zero
// redundant os.Stat calls on the initial fingerprint check, while modified NFOs
// are detected and still perform live disk verification after preparation.
func TestIncrementalScanReusesWalkedNFOStampsAndVerifiesChangedItems(t *testing.T) {
	root := t.TempDir()
	writeScanFile(t, root, "MovieA/a.strm", "http://media.test/a.mp4")
	writeScanFile(t, root, "MovieA/a.nfo", "<movie><title>Movie A</title></movie>")
	writeScanFile(t, root, "MovieB/b.strm", "http://media.test/b.mp4")
	writeScanFile(t, root, "MovieB/movie.nfo", "<movie><title>Movie B</title></movie>")
	writeScanFile(t, root, "Show/tvshow.nfo", "<tvshow><title>Series</title></tvshow>")
	writeScanFile(t, root, "Show/Season 1/S01E01.strm", "http://media.test/e1.mp4")
	writeScanFile(t, root, "Show/Season 1/S01E01.nfo", "<episodedetails><title>Ep 1</title><season>1</season><episode>1</episode></episodedetails>")
	writeScanFile(t, root, "Show/Season 1/S01E02.strm", "http://media.test/e2.mp4")
	writeScanFile(t, root, "Show/Season 1/S01E02.nfo", "<episodedetails><title>Ep 2</title><season>1</season><episode>2</episode></episodedetails>")

	database, err := store.Open(filepath.Join(t.TempDir(), "scan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	library, err := database.AddLibrary("Mixed", root, store.LibraryMixed)
	if err != nil {
		t.Fatal(err)
	}

	first, err := Scan(context.Background(), database, library)
	if err != nil || first.Added != 4 || first.Success != 4 {
		t.Fatalf("initial scan = %+v err=%v", first, err)
	}

	metadataLiveStatCalls.Store(0)
	second, err := Scan(context.Background(), database, library)
	if err != nil || second.Skipped != 4 || second.Updated != 0 || second.Failed != 0 {
		t.Fatalf("unchanged scan = %+v err=%v", second, err)
	}
	if liveCalls := metadataLiveStatCalls.Load(); liveCalls != 0 {
		t.Fatalf("unchanged incremental scan executed %d live os.Stat calls, want 0", liveCalls)
	}

	writeScanFile(t, root, "MovieA/a.nfo", "<movie><title>Movie A Updated</title></movie>")
	metadataLiveStatCalls.Store(0)
	third, err := Scan(context.Background(), database, library)
	if err != nil || third.Updated != 1 || third.Skipped != 3 || third.Success != 1 {
		t.Fatalf("modified scan = %+v err=%v", third, err)
	}
	if liveCalls := metadataLiveStatCalls.Load(); liveCalls == 0 {
		t.Fatal("modified item skipped post-prepare live disk verification")
	}
}
