package scanner

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"emby-go/internal/store"
)

func TestRefreshTargetsFailedWritePreservesPreviousSources(t *testing.T) {
	output := capturePerformanceLogs(t)
	root := t.TempDir()
	for _, name := range []string{"a/movie", "b/movie-CD1", "b/movie-CD2"} {
		writeScanFile(t, root, name+".strm", "https://media.test/movie.mp4")
		writeScanFile(t, root, name+".nfo", "<movie><title>Original</title></movie>")
	}
	database, library := scanLibrary(t, root)
	requireScan(t, database, library, Result{Added: 2, Success: 2})
	writeScanFile(t, root, "a/movie.nfo", "<movie><title>Changed</title></movie>")
	writeScanFile(t, root, "b/movie-CD2.nfo", "<movie><title>Rejected</title></movie>")
	removed := filepath.Join(root, "b", "movie-CD1.strm")
	if err := os.Remove(removed); err != nil {
		t.Fatal(err)
	}
	connection, err := sql.Open("sqlite", filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.Exec(`CREATE TRIGGER reject_refresh BEFORE INSERT ON movies
WHEN NEW.title = 'Rejected' BEGIN SELECT RAISE(ABORT, 'refresh write rejected'); END`); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(root, "a", "movie.nfo")
	result, err := RefreshTargets(context.Background(), database, library, []RefreshTarget{
		{Directory: filepath.Dir(first), Files: []string{first}, ForceMetadata: true},
		{Directory: filepath.Dir(removed), Files: []string{removed}},
	}, nil, false)
	if err == nil || !strings.Contains(err.Error(), "refresh write rejected") || result.Added+result.Updated+result.Deleted != 0 {
		t.Fatalf("failed write reported a successful change: %+v %v", result, err)
	}
	if writes := performanceRecords(t, output, "扫描落库批次耗时"); len(writes) != 1 || writes[0]["movies"] != float64(2) {
		t.Fatalf("failed scan batch was retried or split: %v", writes)
	}
	movies := visible(t, database)
	if len(movies) != 2 || movies[0].Title != "Original" || movies[1].Title != "Original" {
		t.Fatalf("failed batch changed the old movie index: %+v", movies)
	}
	if _, err := database.MovieIDByPath(removed); err != nil {
		t.Fatalf("old CD1 removed while its replacement failed: %v", err)
	}
}

func TestRefreshFilesUnicodeCDAndLiteralPrefixDeletion(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"ÄMovie-CD1", "ÄMovie-CD2", "Other", "a_b", "axb", "a%b", "azb", "bang!a"} {
		writeScanFile(t, root, name+".strm", "http://media.test/movie.mp4")
		writeScanFile(t, root, name+".nfo", "<movie><title>Old</title></movie>")
	}
	database, library := scanLibrary(t, root)
	requireScan(t, database, library, Result{Added: 7, Success: 7})
	if err := os.Remove(filepath.Join(root, "ÄMovie-CD1.strm")); err != nil {
		t.Fatal(err)
	}
	result, err := RefreshFiles(context.Background(), database, library, []string{filepath.Join(root, "ÄMovie-CD1.strm")}, nil)
	if err != nil || !reflect.DeepEqual(result, Result{Added: 1, Deleted: 1, Success: 1}) {
		t.Fatalf("Unicode CD refresh: %+v %v", result, err)
	}
	for _, name := range []string{"a_b", "a%b", "bang!a"} {
		path := filepath.Join(root, name+".strm")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		result, err := RefreshFiles(context.Background(), database, library, []string{path}, nil)
		if err != nil || !reflect.DeepEqual(result, Result{Deleted: 1}) {
			t.Fatalf("literal deletion %q: %+v %v", name, result, err)
		}
	}
	if len(visible(t, database)) != 4 {
		t.Fatal("targeted refresh removed an unrelated source")
	}
}

func TestRefreshFilesIsLocalAndHonorsEvents(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b", "child/c"} {
		writeScanFile(t, root, name+".strm", "http://media.test/movie.mp4\n")
		writeScanFile(t, root, name+".nfo", "<movie><title>Old</title></movie>")
	}
	database, library := scanLibrary(t, root)
	requireScan(t, database, library, Result{Added: 3, Success: 3})
	aPath := filepath.Join(root, "a.nfo")
	before, err := os.Stat(aPath)
	if err != nil {
		t.Fatal(err)
	}
	writeScanFile(t, root, "a.nfo", "<movie><title>New</title></movie>")
	if err := os.Chtimes(aPath, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	writeScanFile(t, root, "b.nfo", "<movie><title>Untouched</title></movie>")
	writeScanFile(t, root, "child/c.strm", "")
	result, err := RefreshFiles(context.Background(), database, library, []string{aPath}, nil)
	if err != nil || !reflect.DeepEqual(result, Result{Updated: 1, Success: 1}) {
		t.Fatalf("local file refresh = %+v, %v", result, err)
	}
	for _, movie := range visible(t, database) {
		want := "Old"
		if filepath.Base(movie.SourcePath) == "a.strm" {
			want = "New"
		}
		if movie.Title != want {
			t.Fatalf("unexpected refresh outside event group: %+v", movie)
		}
	}
	if err := os.Remove(filepath.Join(root, "b.strm")); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshFiles(context.Background(), database, library, []string{aPath}, nil); err != nil {
		t.Fatal(err)
	}
	if len(visible(t, database)) != 3 {
		t.Fatal("single-file event purged an unrelated source")
	}
	result, err = RefreshFiles(context.Background(), database, library, []string{filepath.Join(root, "b.strm")}, nil)
	if err != nil || !reflect.DeepEqual(result, Result{Deleted: 1}) {
		t.Fatalf("local deletion = %+v, %v", result, err)
	}
}

func TestRefreshFilesImageAndUppercaseSTRM(t *testing.T) {
	root := t.TempDir()
	writeScanFile(t, root, "a.STRM", "http://media.test/a.mp4\n")
	writeScanFile(t, root, "a.nfo", "<movie><title>A</title></movie>")
	writeScanFile(t, root, "child/b.strm", "http://media.test/b.mp4\n")
	writeScanFile(t, root, "child/b.nfo", "<movie><title>B</title></movie>")
	database, library := scanLibrary(t, root)
	requireScan(t, database, library, Result{Added: 2, Success: 2})
	result, err := RefreshFiles(context.Background(), database, library, []string{filepath.Join(root, "a.nfo")}, nil)
	if err != nil || !reflect.DeepEqual(result, Result{Updated: 1, Success: 1}) {
		t.Fatalf("uppercase source matching = %+v, %v", result, err)
	}
	writeScanFile(t, root, "poster.jpg", "new image")
	result, err = RefreshFiles(context.Background(), database, library, []string{filepath.Join(root, "poster.jpg")}, nil)
	if err != nil || !reflect.DeepEqual(result, Result{}) {
		t.Fatalf("image refresh crossed directory boundary: %+v, %v", result, err)
	}
}

func TestRefreshFilesCDDeletionAndFallback(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"Movie-CD1", "Movie-CD2", filepath.Join("Other", "Other")} {
		writeScanFile(t, root, name+".strm", "http://media.test/movie.mp4\n")
	}
	writeScanFile(t, root, "Movie.nfo", "<movie><title>Fallback</title></movie>")
	database, library := scanLibrary(t, root)
	requireScan(t, database, library, Result{Added: 2, Success: 1, Pending: 1})
	result, err := RefreshFiles(context.Background(), database, library, []string{filepath.Join(root, "Movie.nfo")}, nil)
	if err != nil || !reflect.DeepEqual(result, Result{Updated: 1, Success: 1}) {
		t.Fatalf("fallback NFO group = %+v, %v", result, err)
	}
	if err := os.Remove(filepath.Join(root, "Movie-CD1.strm")); err != nil {
		t.Fatal(err)
	}
	result, err = RefreshFiles(context.Background(), database, library, []string{filepath.Join(root, "Movie-CD1.strm")}, nil)
	if err != nil || !reflect.DeepEqual(result, Result{Added: 1, Deleted: 1, Success: 1}) {
		t.Fatalf("CD1 deletion = %+v, %v", result, err)
	}
	fingerprints, err := database.ScanFingerprints(library.ID)
	if err != nil || len(fingerprints) != 2 {
		t.Fatalf("unrelated movie was lost: %+v, %v", fingerprints, err)
	}
}

// TestRefreshFilesMovieNFORefreshesDirectoryFallbacks verifies that a
// movie.nfo event refreshes unrelated-named STRM sources in the same folder,
// including when the NFO modification time is preserved. The t parameter controls
// the test lifetime and provides assertion reporting.
func TestRefreshFilesMovieNFORefreshesDirectoryFallbacks(t *testing.T) {
	root := t.TempDir()
	writeScanFile(t, root, "FilmA.strm", "http://media.test/a.mp4\n")
	writeScanFile(t, root, "FilmB.strm", "http://media.test/b.mp4\n")
	writeScanFile(t, root, "movie.nfo", "<movie><title>Old</title></movie>")
	database, library := scanLibrary(t, root)
	requireScan(t, database, library, Result{Added: 2, Success: 2})

	movieNFO := filepath.Join(root, "movie.nfo")
	before, err := os.Stat(movieNFO)
	if err != nil {
		t.Fatal(err)
	}
	writeScanFile(t, root, "movie.nfo", "<movie><title>New</title></movie>")
	if err := os.Chtimes(movieNFO, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}

	result, err := RefreshFiles(context.Background(), database, library, []string{movieNFO}, nil)
	if err != nil || !reflect.DeepEqual(result, Result{Updated: 2, Success: 2}) {
		t.Fatalf("directory movie.nfo refresh = %+v, %v", result, err)
	}
	for _, movie := range visible(t, database) {
		if movie.Title != "New" {
			t.Fatalf("movie.nfo refresh did not update every directory source: %+v", movie)
		}
	}
}

// TestAffectedGroupsMovieNFOExcludesTelevisionSources verifies that the
// directory-level movie.nfo event does not select mixed-library TV episodes.
// The t parameter controls the temporary fixture and assertion reporting.
func TestAffectedGroupsMovieNFOExcludesTelevisionSources(t *testing.T) {
	root := t.TempDir()
	seasonDirectory := filepath.Join(root, "Series", "Season 1")
	if err := os.MkdirAll(seasonDirectory, 0755); err != nil {
		t.Fatal(err)
	}
	writeScanFile(t, root, filepath.Join("Series", "tvshow.nfo"), "<tvshow><title>Series</title></tvshow>")
	source := filepath.Join(seasonDirectory, "Series.S01E01.strm")
	writeScanFile(t, root, filepath.Join("Series", "Season 1", "Series.S01E01.strm"), "http://media.test/episode.mp4\n")
	writeScanFile(t, root, filepath.Join("Series", "Season 1", "Series.S01E01.nfo"), "<episodedetails><title>Episode</title><season>1</season><episode>1</episode></episodedetails>")
	movieNFO := filepath.Join(seasonDirectory, "movie.nfo")
	writeScanFile(t, root, filepath.Join("Series", "Season 1", "movie.nfo"), "<movie><title>Wrong</title></movie>")

	database := newStore(t, root)
	library, err := database.AddLibrary("mixed", root, store.LibraryMixed)
	if err != nil {
		t.Fatal(err)
	}
	groups := affectedGroups(library, []string{movieNFO})
	if groups[groupKey(source)] {
		t.Fatalf("television source was selected by movie.nfo event: %v", groups)
	}
}

func TestRefreshDirectoryScopesAndBoundaries(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"one/a", "one/child/b", "one-more/c"} {
		writeScanFile(t, root, name+".strm", "http://media.test/movie.mp4\n")
		writeScanFile(t, root, name+".nfo", "<movie><title>Movie</title></movie>")
	}
	database, library := scanLibrary(t, root)
	requireScan(t, database, library, Result{Added: 3, Success: 3})
	for _, name := range []string{"one/a.strm", "one/a.nfo", "one/child/b.strm", "one/child/b.nfo", "one/child", "one"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	result, err := RefreshDirectory(context.Background(), database, library, filepath.Join(root, "one"), true, nil)
	if err != nil || !reflect.DeepEqual(result, Result{Deleted: 2}) || len(visible(t, database)) != 1 {
		t.Fatalf("subtree deletion escaped prefix: %+v, %v", result, err)
	}
	if _, err := RefreshDirectory(context.Background(), database, library, filepath.Dir(root), true, nil); err == nil {
		t.Fatal("outside directory should be rejected")
	}
	if _, err := RefreshFiles(context.Background(), database, library, []string{filepath.Join(filepath.Dir(root), "outside.strm")}, nil); err == nil {
		t.Fatal("outside file should be rejected")
	}
	library.Path = filepath.Join(root, "offline")
	if _, err := RefreshDirectory(context.Background(), database, library, library.Path, true, nil); err == nil {
		t.Fatal("offline root must not purge index")
	}
}
