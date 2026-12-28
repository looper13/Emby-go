package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"emby-go/internal/store"
)

// alternateMovie loads a fixture movie and fails the test when its source identity disappeared.
// t owns the test, database is the fixture store, and path identifies the indexed primary STRM.
// It returns the complete stored movie.
func alternateMovie(t *testing.T, database *store.Store, path string) store.Movie {
	t.Helper()
	id, err := database.MovieIDByPath(path)
	if err != nil {
		t.Fatalf("find indexed source %s: %v", path, err)
	}
	movie, err := database.Movie(id)
	if err != nil {
		t.Fatal(err)
	}
	return movie
}

// alternateNames returns the persisted version labels in their advertised order.
// movie is the indexed fixture item. It returns an empty slice for a single-source item.
func alternateNames(movie store.Movie) []string {
	names := make([]string, 0, len(movie.AlternateVersions))
	for _, version := range movie.AlternateVersions {
		names = append(names, version.Name)
	}
	return names
}

// requireAlternateScan runs a complete fixture scan and rejects processing failures.
// t owns the test, database is the fixture store, and library bounds the scan roots.
// It returns the completed counters.
func requireAlternateScan(t *testing.T, database *store.Store, library store.Library) Result {
	t.Helper()
	result, err := Scan(context.Background(), database, library)
	if err != nil || result.Failed != 0 {
		t.Fatalf("scan failed: %+v, %v", result, err)
	}
	return result
}

// TestAlternateVersionsScanAndFileRefresh covers full scans and every changed-file entry point.
// t owns the temporary library, index, and grouped source files.
func TestAlternateVersionsScanAndFileRefresh(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "Film")
	database := newStore(t, root)
	library, err := database.AddLibrary("versions", root)
	if err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(directory, "Film.StRm")
	cPath := filepath.Join(directory, "Film-c.STRM")
	uPath := filepath.Join(directory, "Film - U.strm")
	nfoPath := filepath.Join(directory, "Film.nfo")
	writeScanFile(t, directory, filepath.Base(primary), "https://media.test/main.mp4")
	writeScanFile(t, directory, filepath.Base(cPath), "https://media.test/c.mkv")
	writeScanFile(t, directory, filepath.Base(uPath), "https://media.test/u.webm")
	writeScanFile(t, directory, "Film.nfo", "<movie><title>Film</title></movie>")
	writeScanFile(t, directory, "Other.strm", "https://media.test/other.mp4")
	writeScanFile(t, directory, "Other.nfo", "<movie><title>Other</title></movie>")
	initial := requireAlternateScan(t, database, library)
	if initial.Added != 2 {
		t.Fatalf("initial scan = %+v", initial)
	}
	movie := alternateMovie(t, database, primary)
	primaryID := movie.ID
	if got := alternateNames(movie); !reflect.DeepEqual(got, []string{"C", "U"}) {
		t.Fatalf("version labels = %v", got)
	}
	for _, path := range []string{cPath, uPath} {
		if id, err := database.MovieIDByPath(path); !store.NotFound(err) {
			t.Fatalf("alternate has independent row %d: %s (%v)", id, path, err)
		}
	}
	if steady := requireAlternateScan(t, database, library); steady.Skipped != 2 || steady.Updated != 0 {
		t.Fatalf("steady scan = %+v", steady)
	}

	// Same-container URL edits must publish a new fingerprint and preserve source identity.
	writeScanFile(t, directory, filepath.Base(cPath), "https://media.test/c-new.mkv")
	changed := requireAlternateScan(t, database, library)
	if changed.Updated != 1 {
		t.Fatalf("same-container edit = %+v", changed)
	}
	if steady := requireAlternateScan(t, database, library); steady.Updated != 0 {
		t.Fatalf("same-container baseline was not stable: %+v", steady)
	}

	// A newly created sibling is immediately attached through the file event path.
	director := filepath.Join(directory, "Film - Director.strm")
	writeScanFile(t, directory, filepath.Base(director), "https://media.test/director.mp4")
	result, err := RefreshFiles(context.Background(), database, library, []string{director}, nil)
	if err != nil || result.Failed != 0 || result.Updated != 1 {
		t.Fatalf("alternate creation refresh = %+v, %v", result, err)
	}
	if got := alternateNames(alternateMovie(t, database, primary)); !reflect.DeepEqual(got, []string{"C", "Director", "U"}) {
		t.Fatalf("created sibling labels = %v", got)
	}

	// Primary and alternate sidecar events both refresh the anchor group.
	writeScanFile(t, directory, "Film.nfo", "<movie><title>New title</title></movie>")
	if result, err = RefreshFiles(context.Background(), database, library, []string{nfoPath}, nil); err != nil || result.Updated != 1 {
		t.Fatalf("primary NFO refresh = %+v, %v", result, err)
	}
	if got := alternateMovie(t, database, primary).Title; got != "New title" {
		t.Fatalf("primary title = %q", got)
	}
	directorNFO := filepath.Join(directory, "Film - Director.nfo")
	writeScanFile(t, directory, filepath.Base(directorNFO), "<movie><title>Version metadata</title></movie>")
	if result, err = RefreshFiles(context.Background(), database, library, []string{directorNFO}, nil); err != nil || result.Updated != 1 {
		t.Fatalf("alternate NFO refresh = %+v, %v", result, err)
	}
	writeScanFile(t, directory, filepath.Base(cPath), "https://media.test/c.mp4")
	if result, err = ReconcileFiles(context.Background(), database, library, []string{cPath}, nil); err != nil || result.Updated != 1 {
		t.Fatalf("alternate reconcile = %+v, %v", result, err)
	}
	movie = alternateMovie(t, database, primary)
	if movie.AlternateVersions[0].Container != "mp4" {
		t.Fatalf("updated container = %+v", movie.AlternateVersions)
	}
	writeScanFile(t, directory, filepath.Base(director), "https://media.test/director.webm")
	if result, err = RescanOne(database, library, director); err != nil || result.Updated != 1 {
		t.Fatalf("single alternate reindex = %+v, %v", result, err)
	}
	if result, err = RescanOne(database, library, primary); err != nil || result.Updated != 1 {
		t.Fatalf("single primary reindex = %+v, %v", result, err)
	}
	if err := os.Remove(uPath); err != nil {
		t.Fatal(err)
	}
	if result, err = RefreshFiles(context.Background(), database, library, []string{uPath}, nil); err != nil || result.Updated != 1 {
		t.Fatalf("deleted alternate refresh = %+v, %v", result, err)
	}
	for _, path := range []string{cPath, director} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if result, err = RefreshDirectory(context.Background(), database, library, directory, false, nil); err != nil || result.Updated != 1 {
		t.Fatalf("directory version removal = %+v, %v", result, err)
	}
	movie = alternateMovie(t, database, primary)
	if movie.ID != primaryID || len(movie.AlternateVersions) != 0 || movie.Title != "New title" {
		t.Fatalf("primary identity or metadata changed: %+v", movie)
	}
	if steady := requireAlternateScan(t, database, library); steady.Updated != 0 || steady.Skipped != 2 {
		t.Fatalf("final single-source baseline = %+v", steady)
	}
}

// TestAlternateVersionsProtectOwnedRowsAndMissingPrimary keeps historical user and manual data intact.
// t owns the temporary library and each protected legacy fixture row.
func TestAlternateVersionsProtectOwnedRowsAndMissingPrimary(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "Film")
	database := newStore(t, root)
	library, err := database.AddLibrary("legacy", root)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"Film-C.strm", "Film-U.strm", "Film - Clean.strm"}
	for _, name := range paths {
		writeScanFile(t, directory, name, "https://media.test/"+name+".mp4")
		writeScanFile(t, directory, name[:len(name)-len(".strm")]+".nfo", "<movie><title>Legacy</title></movie>")
	}
	requireAlternateScan(t, database, library)
	favorite := alternateMovie(t, database, filepath.Join(directory, paths[0]))
	if err := database.SetFavorite(favorite.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(directory, "Film-C.nfo")); err != nil {
		t.Fatal(err)
	}
	manual := alternateMovie(t, database, filepath.Join(directory, paths[1]))
	manual.Status = "manual"
	if _, err := database.UpsertMovie(manual, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(directory, "Film.strm")
	writeScanFile(t, directory, filepath.Base(primary), "https://media.test/main.mp4")
	writeScanFile(t, directory, "Film.nfo", "<movie><title>Primary</title></movie>")
	grouped := requireAlternateScan(t, database, library)
	if grouped.Deleted != 1 {
		t.Fatalf("unowned row was not folded into its primary: %+v", grouped)
	}
	movie := alternateMovie(t, database, primary)
	if got := alternateNames(movie); !reflect.DeepEqual(got, []string{"Clean"}) {
		t.Fatalf("protected versions were published twice: %v", got)
	}
	if got := alternateMovie(t, database, favorite.SourcePath); got.ID != favorite.ID {
		t.Fatalf("favorite row changed identity: %+v", got)
	}
	if got := alternateMovie(t, database, manual.SourcePath); got.ID != manual.ID || got.Status != "manual" {
		t.Fatalf("manual row changed: %+v", got)
	}
	if favoriteAfter := alternateMovie(t, database, favorite.SourcePath); favoriteAfter.ID != favorite.ID || favoriteAfter.Title != favorite.Title {
		t.Fatalf("user-owned row without NFO lost title: before=%+v after=%+v", favorite, favoriteAfter)
	}
	if data, err := database.Data(favorite.ID); err != nil || !data.IsFavorite {
		t.Fatalf("user-owned row without NFO lost favorite: %+v, %v", data, err)
	}
	writeScanFile(t, directory, "Film-C.nfo", "<movie><title>Favorite updated</title></movie>")
	refresh, err := RefreshFiles(context.Background(), database, library, []string{filepath.Join(directory, "Film-C.nfo")}, nil)
	if err != nil || refresh.Updated != 2 {
		t.Fatalf("owned alternate NFO refresh = %+v, %v", refresh, err)
	}
	if favoriteAfter := alternateMovie(t, database, favorite.SourcePath); favoriteAfter.ID != favorite.ID || favoriteAfter.Title != "Favorite updated" {
		t.Fatalf("owned alternate metadata did not refresh independently: %+v", favoriteAfter)
	}
	if err := os.Remove(filepath.Join(directory, "Film-U.nfo")); err != nil {
		t.Fatal(err)
	}
	if refresh, err = RefreshFiles(context.Background(), database, library, []string{filepath.Join(directory, "Film-U.nfo")}, nil); err != nil || refresh.Failed != 0 {
		t.Fatalf("missing manual NFO refresh = %+v, %v", refresh, err)
	}
	if got := alternateMovie(t, database, manual.SourcePath); got.ID != manual.ID || got.Status != "manual" || got.Title != manual.Title {
		t.Fatalf("manual row without NFO lost metadata: %+v", got)
	}
	if err := database.SetFavorite(movie.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	result, err := RefreshFiles(context.Background(), database, library, []string{primary}, nil)
	if err != nil || result.Failed != 1 || result.Deleted != 0 || len(result.Failures) != 1 || result.Failures[0].Source != primary {
		t.Fatalf("missing owned primary protection = %+v, %v", result, err)
	}
	if got, err := database.Movie(movie.ID); err != nil || !reflect.DeepEqual(got.AlternateVersions, movie.AlternateVersions) {
		t.Fatalf("missing owned primary lost index: %+v, %v", got, err)
	}
	if data, err := database.Data(movie.ID); err != nil || !data.IsFavorite {
		t.Fatalf("missing primary lost favorite: %+v, %v", data, err)
	}
	writeScanFile(t, directory, filepath.Base(primary), "https://media.test/main-restored.mp4")
	requireAlternateScan(t, database, library)
	if got := alternateMovie(t, database, primary); got.ID != movie.ID {
		t.Fatalf("restored primary identity changed: %+v", got)
	}
}

// TestAlternateVersionsMissingUnownedPrimaryReconciles confirms explicit removal keeps normal source cleanup semantics.
// t owns the fixture and its unowned primary index row.
func TestAlternateVersionsMissingUnownedPrimaryReconciles(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "Film")
	database := newStore(t, root)
	library, err := database.AddLibrary("unowned", root)
	if err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(directory, "Film.strm")
	writeScanFile(t, directory, filepath.Base(primary), "https://media.test/main.mp4")
	writeScanFile(t, directory, "Film.nfo", "<movie><title>Primary</title></movie>")
	writeScanFile(t, directory, "Film-C.strm", "https://media.test/c.mp4")
	requireAlternateScan(t, database, library)
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	result, err := RefreshFiles(context.Background(), database, library, []string{primary}, nil)
	if err != nil || result.Failed != 0 || result.Deleted != 1 || result.Added != 1 {
		t.Fatalf("unowned primary removal = %+v, %v", result, err)
	}
	if _, err := database.MovieIDByPath(primary); !store.NotFound(err) {
		t.Fatalf("removed primary remained indexed: %v", err)
	}
	if got := alternateMovie(t, database, filepath.Join(directory, "Film-C.strm")); len(got.AlternateVersions) != 0 {
		t.Fatalf("anchor-less source was not standalone: %+v", got)
	}
}

// TestAlternateVersionsMissingOwnedAlternateIsProtected verifies cleanup does not erase missing user-owned alternate rows.
// t owns the temporary library and the historical standalone row.
func TestAlternateVersionsMissingOwnedAlternateIsProtected(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "Film")
	database := newStore(t, root)
	library, err := database.AddLibrary("missing owned alternate", root)
	if err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(directory, "Film.strm")
	alternate := filepath.Join(directory, "Film-C.strm")
	writeScanFile(t, directory, filepath.Base(alternate), "https://media.test/c.mp4")
	writeScanFile(t, directory, "Film-C.nfo", "<movie><title>Old alternate</title></movie>")
	requireAlternateScan(t, database, library)
	old := alternateMovie(t, database, alternate)
	if err := database.SetFavorite(old.ID, true); err != nil {
		t.Fatal(err)
	}
	writeScanFile(t, directory, filepath.Base(primary), "https://media.test/main.mp4")
	writeScanFile(t, directory, "Film.nfo", "<movie><title>Main</title></movie>")
	requireAlternateScan(t, database, library)
	if err := os.Remove(alternate); err != nil {
		t.Fatal(err)
	}
	result, err := Scan(context.Background(), database, library)
	if err != nil || result.Failed != 1 || result.Deleted != 0 {
		t.Fatalf("missing owned alternate scan = %+v, %v", result, err)
	}
	if after, err := database.Movie(old.ID); err != nil || after.Title != old.Title {
		t.Fatalf("missing owned alternate row removed: %+v, %v", after, err)
	}
	if data, err := database.Data(old.ID); err != nil || !data.IsFavorite {
		t.Fatalf("missing owned alternate lost favorite: %+v, %v", data, err)
	}
}

// TestAlternateVersionsInvalidPrimaryPreservesGroup retains a playable old group during an invalid anchor update.
// t owns the temporary sources and validates the failure path before restoring the primary.
func TestAlternateVersionsInvalidPrimaryPreservesGroup(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "Film")
	database := newStore(t, root)
	library, err := database.AddLibrary("invalid primary", root)
	if err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(directory, "Film.strm")
	writeScanFile(t, directory, filepath.Base(primary), "https://media.test/main.mp4")
	writeScanFile(t, directory, "Film.nfo", "<movie><title>Primary</title></movie>")
	writeScanFile(t, directory, "Film-C.strm", "https://media.test/c.mp4")
	requireAlternateScan(t, database, library)
	before := alternateMovie(t, database, primary)
	writeScanFile(t, directory, filepath.Base(primary), "ed2k://invalid-main")
	result, err := Scan(context.Background(), database, library)
	if err != nil || result.Failed != 1 || result.Updated != 0 || result.Deleted != 0 {
		t.Fatalf("invalid primary scan = %+v, %v", result, err)
	}
	if after := alternateMovie(t, database, primary); !reflect.DeepEqual(after, before) {
		t.Fatalf("invalid primary replaced old group: before=%+v after=%+v", before, after)
	}
	writeScanFile(t, directory, filepath.Base(primary), "https://media.test/main-restored.mp4")
	writeScanFile(t, directory, "Film-C.strm", "ed2k://invalid-version")
	result = requireAlternateScan(t, database, library)
	if result.Incompatible != 1 || len(alternateMovie(t, database, primary).AlternateVersions) != 0 {
		t.Fatalf("invalid alternate was not excluded: %+v", result)
	}
	if steady := requireAlternateScan(t, database, library); steady.Updated != 0 || steady.Skipped != 1 {
		t.Fatalf("invalid-alternate baseline was not stable: %+v", steady)
	}
}

// TestAlternateVersionsInventoryChangeDefersPublication rejects a group whose membership changes while read.
// t owns the temporary sources and the restored metadata stat hook.
func TestAlternateVersionsInventoryChangeDefersPublication(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "Film")
	database := newStore(t, root)
	library, err := database.AddLibrary("changing versions", root)
	if err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(directory, "Film.strm")
	writeScanFile(t, directory, filepath.Base(primary), "https://media.test/main.mp4")
	writeScanFile(t, directory, "Film.nfo", "<movie><title>Primary</title></movie>")
	writeScanFile(t, directory, "Film-C.strm", "https://media.test/c.mp4")
	requireAlternateScan(t, database, library)
	before := alternateMovie(t, database, primary)
	originalStat := metadataStat
	mutated := false
	// The stat callback receives a dependency path and returns its live file information.
	// It adds a sibling once after inventory capture to exercise the pre-commit consistency check.
	metadataStat = func(path string) (os.FileInfo, error) {
		if path == filepath.Join(directory, "Film-C.nfo") && !mutated {
			mutated = true
			writeScanFile(t, directory, "Film - New.strm", "https://media.test/new.mp4")
		}
		return originalStat(path)
	}
	// The cleanup callback has no parameters or return value and restores the global test hook.
	t.Cleanup(func() { metadataStat = originalStat })
	result, err := Scan(context.Background(), database, library)
	if err != nil || !mutated || result.Failed != 1 || result.Updated != 0 {
		t.Fatalf("changing group scan = %+v, %v (mutated=%v)", result, err, mutated)
	}
	if after := alternateMovie(t, database, primary); !reflect.DeepEqual(after, before) {
		t.Fatalf("changing group was partially committed: before=%+v after=%+v", before, after)
	}
	metadataStat = originalStat
	requireAlternateScan(t, database, library)
	if got := alternateNames(alternateMovie(t, database, primary)); !reflect.DeepEqual(got, []string{"C", "New"}) {
		t.Fatalf("retry did not publish the complete inventory: %v", got)
	}
}

// TestAlternateVersionsRespectRootsTelevisionAndCDParts keeps grouping local and preserves existing media semantics.
// t owns two directory roots and a mixed-content fixture library.
func TestAlternateVersionsRespectRootsTelevisionAndCDParts(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first")
	second := filepath.Join(root, "second")
	firstFilm := filepath.Join(first, "Film")
	secondFilm := filepath.Join(second, "Film")
	for _, directory := range []string{firstFilm, secondFilm} {
		writeScanFile(t, directory, "Film.strm", "https://media.test/"+filepath.Base(filepath.Dir(directory))+".mp4")
		writeScanFile(t, directory, "Film.nfo", "<movie><title>Film</title></movie>")
		writeScanFile(t, directory, "Film-C.strm", "https://media.test/c.mp4")
	}
	writeScanFile(t, firstFilm, "Film-CD1.strm", "https://media.test/part1.mp4")
	writeScanFile(t, firstFilm, "Film-CD1.nfo", "<movie><title>CD Film</title></movie>")
	writeScanFile(t, firstFilm, "Film-CD2.strm", "https://media.test/part2.mp4")
	television := filepath.Join(first, "Show.S01E01")
	writeScanFile(t, television, "Show.S01E01.strm", "https://media.test/episode.mp4")
	writeScanFile(t, television, "Show.S01E01.nfo", "<episodedetails><title>Episode</title><season>1</season><episode>1</episode></episodedetails>")
	writeScanFile(t, television, "Show.S01E01-C.strm", "https://media.test/episode-alt.mp4")
	writeScanFile(t, television, "Show.S01E01-C.nfo", "<episodedetails><title>Episode C</title><season>1</season><episode>1</episode></episodedetails>")
	database := newStore(t, root)
	library, err := database.AddDirectoryLibrary("mixed roots", []string{first, second}, store.LibraryMixed, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	requireAlternateScan(t, database, library)
	firstPrimary := alternateMovie(t, database, filepath.Join(firstFilm, "Film.strm"))
	secondPrimary := alternateMovie(t, database, filepath.Join(secondFilm, "Film.strm"))
	if len(firstPrimary.AlternateVersions) != 1 || len(secondPrimary.AlternateVersions) != 1 || firstPrimary.AlternateVersions[0].Path == secondPrimary.AlternateVersions[0].Path {
		t.Fatalf("root version groups crossed: first=%+v second=%+v", firstPrimary, secondPrimary)
	}
	cd := alternateMovie(t, database, filepath.Join(firstFilm, "Film-CD1.strm"))
	if !reflect.DeepEqual(cd.AdditionalParts, []string{filepath.Join(firstFilm, "Film-CD2.strm")}) || len(cd.AlternateVersions) != 0 {
		t.Fatalf("CD group changed: %+v", cd)
	}
	for _, name := range []string{"Show.S01E01.strm", "Show.S01E01-C.strm"} {
		episode := alternateMovie(t, database, filepath.Join(television, name))
		if episode.Television == nil || len(episode.AlternateVersions) != 0 {
			t.Fatalf("TV version became a movie alternate: %+v", episode)
		}
	}
	changed := filepath.Join(firstFilm, "Film - Director.strm")
	writeScanFile(t, firstFilm, filepath.Base(changed), "https://media.test/director.mp4")
	result, err := RefreshFiles(context.Background(), database, library, []string{changed}, nil)
	if err != nil || result.Updated != 1 {
		t.Fatalf("first-root refresh = %+v, %v", result, err)
	}
	if after := alternateMovie(t, database, secondPrimary.SourcePath); !reflect.DeepEqual(after, secondPrimary) {
		t.Fatalf("first-root refresh changed second root: before=%+v after=%+v", secondPrimary, after)
	}
	if after := alternateMovie(t, database, cd.SourcePath); !reflect.DeepEqual(after, cd) {
		t.Fatalf("movie-version refresh changed CD group: before=%+v after=%+v", cd, after)
	}
}

// TestAlternateVersionsRecognizesEpisodeNFOWithoutPathMarkers keeps custom-named episodes independent.
// t owns a mixed library whose episode directory and filenames also match movie-version naming.
func TestAlternateVersionsRecognizesEpisodeNFOWithoutPathMarkers(t *testing.T) {
	root := t.TempDir()
	database := newStore(t, root)
	library, err := database.AddDirectoryLibrary("NFO classified mixed library", []string{root}, store.LibraryMixed, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	episodes := filepath.Join(root, "Film")
	for _, name := range []string{"Film", "Film-C"} {
		writeScanFile(t, episodes, name+".strm", "https://media.test/"+name+".mp4")
		writeScanFile(t, episodes, name+".nfo", "<episodedetails><title>Episode</title><season>1</season><episode>1</episode></episodedetails>")
	}
	movies := filepath.Join(root, "Movie")
	writeScanFile(t, movies, "Movie.strm", "https://media.test/movie.mp4")
	writeScanFile(t, movies, "Movie.nfo", "<movie><title>Movie</title></movie>")
	writeScanFile(t, movies, "Movie-C.strm", "https://media.test/movie-c.mp4")
	if result := requireAlternateScan(t, database, library); result.Added != 3 {
		t.Fatalf("NFO-based classification lost a source: %+v", result)
	}
	for _, name := range []string{"Film.strm", "Film-C.strm"} {
		episode := alternateMovie(t, database, filepath.Join(episodes, name))
		if episode.Television == nil || len(episode.AlternateVersions) != 0 {
			t.Fatalf("NFO-classified episode became a movie version: %+v", episode)
		}
		versions, err := database.TVEpisodeVersions(episode.ID)
		if err != nil || len(versions) != 2 || versions[0].ID == versions[1].ID {
			t.Fatalf("logical episode versions = %+v, %v", versions, err)
		}
	}
	if got := alternateNames(alternateMovie(t, database, filepath.Join(movies, "Movie.strm"))); !reflect.DeepEqual(got, []string{"C"}) {
		t.Fatalf("ordinary movie grouping changed: %v", got)
	}
	writeScanFile(t, episodes, "Film-C.nfo", "<episodedetails><title>Updated episode</title><season>1</season><episode>1</episode></episodedetails>")
	if result, err := RefreshFiles(context.Background(), database, library, []string{filepath.Join(episodes, "Film-C.nfo")}, nil); err != nil || result.Failed != 0 {
		t.Fatalf("custom-named episode refresh = %+v, %v", result, err)
	}
	if got := alternateMovie(t, database, filepath.Join(episodes, "Film-C.strm")); got.Title != "Updated episode" {
		t.Fatalf("custom-named episode did not refresh: %+v", got)
	}
}

// TestAlternateVersionsProtectedBrokenSourcesDoNotBlockPrimary keeps owned siblings outside group reads.
// t runs empty-file and denied-read cases for each independently protected legacy source.
func TestAlternateVersionsProtectedBrokenSourcesDoNotBlockPrimary(t *testing.T) {
	for _, protection := range []string{"favorite", "manual", "list", "deletion"} {
		for _, failure := range []string{"empty", "denied"} {
			// The subtest callback checks one protection and read-failure combination.
			// t owns its isolated library, content hook, and preserved legacy metadata.
			t.Run(protection+"_"+failure, func(t *testing.T) {
				root := t.TempDir()
				directory := filepath.Join(root, "Film")
				database := newStore(t, root)
				library, err := database.AddLibrary("protected source", root)
				if err != nil {
					t.Fatal(err)
				}
				versionPath := filepath.Join(directory, "Film-C.strm")
				writeScanFile(t, directory, "Film-C.strm", "https://media.test/legacy.mp4")
				writeScanFile(t, directory, "Film-C.nfo", "<movie><title>Legacy</title></movie>")
				requireAlternateScan(t, database, library)
				legacy := alternateMovie(t, database, versionPath)
				switch protection {
				case "favorite":
					err = database.SetFavorite(legacy.ID, true)
				case "manual":
					legacy.Status = "manual"
					_, err = database.UpsertMovie(legacy, 0, time.Now())
				case "list":
					if err = database.InitializeAdministrator("scan-admin", "long-password"); err == nil {
						err = database.SaveJavdbListFavorite(store.JavdbListFavorite{LibraryID: library.ID, MovieID: legacy.ID, ListID: "saved-list", Name: "Saved list"})
					}
				case "deletion":
					err = database.SaveMovieDeletionState(legacy.ID, "deleting")
				}
				if err != nil {
					t.Fatal(err)
				}
				if failure == "empty" {
					writeScanFile(t, directory, "Film-C.strm", "")
				}
				originalRead := alternateVersionReadSource
				var protectedReads atomic.Int32
				// The read callback accepts one STRM path and delegates eligible content reads.
				// Protected path reads are counted and can return a simulated permission error.
				alternateVersionReadSource = func(path string) (string, error) {
					if path == versionPath {
						protectedReads.Add(1)
						if failure == "denied" {
							return "", &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
						}
					}
					return originalRead(path)
				}
				// The cleanup callback restores content reads after the isolated subtest.
				t.Cleanup(func() { alternateVersionReadSource = originalRead })
				primary := filepath.Join(directory, "Film.strm")
				writeScanFile(t, directory, "Film.strm", "https://media.test/main.mp4")
				writeScanFile(t, directory, "Film.nfo", "<movie><title>Primary</title></movie>")
				writeScanFile(t, directory, "Film-C.nfo", "<movie><title>Legacy updated</title></movie>")
				writeScanFile(t, directory, "Film - Clean.strm", "https://media.test/clean.mp4")
				result := requireAlternateScan(t, database, library)
				if result.Deleted != 0 || result.Incompatible != 0 {
					t.Fatalf("protected source affected group results: %+v", result)
				}
				writeScanFile(t, directory, "Film.nfo", "<movie><title>Primary updated</title></movie>")
				if result, err = RefreshFiles(context.Background(), database, library, []string{filepath.Join(directory, "Film.nfo")}, nil); err != nil || result.Failed != 0 || result.Updated == 0 {
					t.Fatalf("primary refresh with protected %s source = %+v, %v", failure, result, err)
				}
				if protectedReads.Load() != 0 {
					t.Fatalf("group read protected STRM %d times", protectedReads.Load())
				}
				movie := alternateMovie(t, database, primary)
				if movie.Title != "Primary updated" || !reflect.DeepEqual(alternateNames(movie), []string{"Clean"}) {
					t.Fatalf("protected source blocked or entered primary group: %+v", movie)
				}
				current := alternateMovie(t, database, versionPath)
				wantTitle := "Legacy updated"
				if protection == "manual" {
					wantTitle = "Legacy"
				}
				if current.ID != legacy.ID || current.Status != legacy.Status || current.Title != wantTitle {
					t.Fatalf("protected standalone metadata changed incorrectly: %+v", current)
				}
				switch protection {
				case "favorite":
					if data, err := database.Data(legacy.ID); err != nil || !data.IsFavorite {
						t.Fatalf("protected favorite disappeared: %+v, %v", data, err)
					}
				case "list":
					if !database.IsJavdbListFavorite(library.ID, "saved-list") {
						t.Fatal("protected list favorite disappeared")
					}
				case "deletion":
					if state, err := database.MovieDeletionState(legacy.ID); err != nil || state != "deleting" {
						t.Fatalf("protected deletion state changed: %q, %v", state, err)
					}
				}
			})
		}
	}
}

// TestAlternateVersionsManualPrimaryWithoutNFOPreservesMetadata keeps operator metadata during membership updates.
// t owns one manually maintained primary, its actor relation, and an alternate added after manual entry.
func TestAlternateVersionsManualPrimaryWithoutNFOPreservesMetadata(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "Film")
	database := newStore(t, root)
	library, err := database.AddLibrary("manual primary", root)
	if err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(directory, "Film.strm")
	writeScanFile(t, directory, "Film.strm", "https://media.test/main.mp4")
	manual := store.Movie{LibraryID: library.ID, SourcePath: primary, OutputDir: directory, Status: "manual", Title: "Manual title", Number: "MAN-001", Plot: "Manual plot", Year: 2026, Genres: []string{"Drama"}, Tags: []string{"Custom tag"}, RuntimeSeconds: 3600}
	id, err := database.UpsertMovie(manual, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ReplaceActors(id, []store.ActorRef{{Name: "Manual actor", AvatarURL: "https://media.test/actor.jpg"}}); err != nil {
		t.Fatal(err)
	}
	before := alternateMovie(t, database, primary)
	beforeActors, err := database.Actors(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Film-C.strm", "Film - Director.strm"} {
		writeScanFile(t, directory, name, fmt.Sprintf("https://media.test/%s.mp4", name))
		result := requireAlternateScan(t, database, library)
		if result.Pending != 0 {
			t.Fatalf("manual primary became pending: %+v", result)
		}
		after := alternateMovie(t, database, primary)
		if len(after.AlternateVersions) == 0 {
			t.Fatalf("manual primary did not receive versions: %+v", after)
		}
		after.UpdatedAt = before.UpdatedAt
		after.AlternateVersions = before.AlternateVersions
		if !reflect.DeepEqual(after, before) {
			t.Fatalf("membership scan replaced manual metadata: before=%+v after=%+v", before, after)
		}
		if afterActors, err := database.Actors(id); err != nil || !reflect.DeepEqual(afterActors, beforeActors) {
			t.Fatalf("membership scan replaced manual actors: before=%+v after=%+v err=%v", beforeActors, afterActors, err)
		}
	}
}

// TestAlternateVersionsDoNotChangeStandaloneAndTVDeletion preserves cleanup outside movie anchor groups.
// t owns independent temporary fixtures for an anchor-less movie and television episode sources.
func TestAlternateVersionsDoNotChangeStandaloneAndTVDeletion(t *testing.T) {
	for _, kind := range []string{"standalone", "television"} {
		// The subtest callback owns one fixture kind and verifies its original missing-source behavior.
		// t is the isolated subtest context. The callback has no return value.
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			directory := filepath.Join(root, "Film")
			name := "Film-C.strm"
			contentType := store.LibraryMovies
			nfo := "<movie><title>Standalone</title></movie>"
			if kind == "television" {
				directory = filepath.Join(root, "Show.S01E01")
				name = "Show.S01E01-C.strm"
				contentType = store.LibraryMixed
				nfo = "<episodedetails><title>Episode C</title><season>1</season><episode>1</episode></episodedetails>"
				writeScanFile(t, directory, "Show.S01E01.strm", "https://media.test/episode.mp4")
				writeScanFile(t, directory, "Show.S01E01.nfo", nfo)
			}
			writeScanFile(t, directory, name, "https://media.test/remove.mp4")
			writeScanFile(t, directory, name[:len(name)-len(".strm")]+".nfo", nfo)
			writeScanFile(t, root, "Other.strm", "https://media.test/other.mp4")
			writeScanFile(t, root, "Other.nfo", "<movie><title>Other</title></movie>")
			database := newStore(t, root)
			library, err := database.AddDirectoryLibrary(kind, []string{root}, contentType, false, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			requireAlternateScan(t, database, library)
			path := filepath.Join(directory, name)
			movie := alternateMovie(t, database, path)
			if err := database.SetFavorite(movie.ID, true); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			result := requireAlternateScan(t, database, library)
			if result.Deleted != 1 {
				t.Fatalf("existing %s deletion changed: %+v", kind, result)
			}
			if _, err := database.Movie(movie.ID); !store.NotFound(err) {
				t.Fatalf("missing %s source still indexed: %v", kind, err)
			}
		})
	}
}
