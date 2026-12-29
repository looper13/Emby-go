package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

// alternateVersionEntry constructs one scan-owned movie and its same-directory alternate.
// libraryID owns the movie, root contains its STRM files, and name supplies the shared filename stem.
// The returned entry replaces the alternate list when a scan commits it.
func alternateVersionEntry(libraryID int64, root, name string) ScannedMovie {
	alternate := AlternateVersion{Name: "C", Path: filepath.Join(root, name+"-C.strm"), Container: "mkv"}
	return ScannedMovie{
		Movie: Movie{
			LibraryID: libraryID, SourcePath: filepath.Join(root, name+".strm"),
			OutputDir: root, Status: "success", Title: name, Genres: []string{"Drama"},
			AlternateVersions: []AlternateVersion{alternate},
		},
		ModTime: time.Unix(1_700_000_000, 0), Fingerprint: "v1:original",
		Actors:                []ActorRef{{Name: "Original actor"}},
		SyncAlternateVersions: true, AlternateVersionPaths: []string{alternate.Path},
	}
}

// requireStoredAlternateVersions reads and checks a movie's persisted alternate list.
// t owns assertions, database provides storage, movieID selects the primary, and want lists expected sources in order.
// It returns the complete stored movie and fails the test on read or value errors.
func requireStoredAlternateVersions(t *testing.T, database *Store, movieID int64, want []AlternateVersion) Movie {
	t.Helper()
	movie, err := database.Movie(movieID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(movie.AlternateVersions, want) {
		t.Fatalf("stored alternate versions = %+v, want %+v", movie.AlternateVersions, want)
	}
	return movie
}

// TestMoviesForProbeIncludesAlternateVersions verifies that the probe candidate
// query preserves same-directory sources for independent media probing.
func TestMoviesForProbeIncludesAlternateVersions(t *testing.T) {
	database, libraryID := newFeatureStore(t)
	entry := alternateVersionEntry(libraryID, "/tmp/av", "ABC-123")
	entry.Movie.NFOPath = "/tmp/av/ABC-123.nfo"
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	movies, err := database.MoviesForProbe(libraryID, "success", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(movies) != 1 || !slices.Equal(movies[0].AlternateVersions, entry.Movie.AlternateVersions) {
		t.Fatalf("probe candidates lost alternate versions: %+v", movies)
	}
}

// TestAlternateVersionsMigratesExistingDatabase checks a database created before the alternate column existed.
// t owns the temporary database and verifies that migration preserves movie identity, fingerprints, and user data.
func TestAlternateVersionsMigratesExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Cleanup waits for feature initialization and closes whichever reopened store is current.
	t.Cleanup(func() {
		database.waitFeaturesReady()
		_ = database.Close()
	})
	database.waitFeaturesReady()
	library, err := database.AddLibrary("Existing", filepath.Join(t.TempDir(), "media"))
	if err != nil {
		t.Fatal(err)
	}
	entry := alternateVersionEntry(library.ID, library.Path, "ABC-123")
	entry.SyncAlternateVersions = false
	entry.Movie.AlternateVersions = nil
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	id, err := database.MovieIDByPath(entry.Movie.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	before := requireStoredAlternateVersions(t, database, id, nil)
	if err := database.SetFavorite(id, true); err != nil {
		t.Fatal(err)
	}
	if err := database.SavePlayback(id, 17_000_000, 2, "2026-12-01T00:00:00Z", 17_000_000); err != nil {
		t.Fatal(err)
	}
	beforeData, err := database.Data(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.db.Exec("ALTER TABLE movies DROP COLUMN alternate_versions"); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	database = reopened
	database.waitFeaturesReady()
	after := requireStoredAlternateVersions(t, database, id, nil)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("migration changed existing movie: before=%+v after=%+v", before, after)
	}
	var encoded string
	if err := database.db.QueryRow("SELECT alternate_versions FROM movies WHERE id=?", id).Scan(&encoded); err != nil || encoded != "[]" {
		t.Fatalf("migrated column default = %q, err=%v", encoded, err)
	}
	afterData, err := database.Data(id)
	if err != nil || afterData != beforeData {
		t.Fatalf("migration changed user data: before=%+v after=%+v err=%v", beforeData, afterData, err)
	}
	fingerprints, err := database.ScanFingerprints(library.ID)
	if err != nil || fingerprints[entry.Movie.SourcePath] != entry.Fingerprint {
		t.Fatalf("migration changed scan fingerprints: %v, %v", fingerprints, err)
	}
	if err := database.ensureMovieAlternateVersionsColumn(); err != nil {
		t.Fatalf("repeated migration: %v", err)
	}
}

// TestAlternateVersionsScanSynchronizesSources verifies replacement, indexed reads, and explicit clearing.
// t owns the store and ensures only SyncAlternateVersions writes the persisted scan-owned list.
func TestAlternateVersionsScanSynchronizesSources(t *testing.T) {
	database, libraryID := newFeatureStore(t)
	database.waitFeaturesReady()
	entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", "ABC-123"), "ABC-123")
	extended := AlternateVersion{Name: "Extended", Path: filepath.Join(entry.Movie.OutputDir, "ABC-123 - Extended.strm"), Container: "mp4"}
	entry.Movie.AlternateVersions = append(entry.Movie.AlternateVersions, extended)
	entry.AlternateVersionPaths = append(entry.AlternateVersionPaths, extended.Path)
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	id, err := database.MovieIDByPath(entry.Movie.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	requireStoredAlternateVersions(t, database, id, entry.Movie.AlternateVersions)
	byID, err := database.MoviesByIDs([]int64{id})
	if err != nil || !slices.Equal(byID[id].AlternateVersions, entry.Movie.AlternateVersions) {
		t.Fatalf("batched movie read lost alternate sources: %+v, %v", byID, err)
	}
	sources, err := database.ScanSources(libraryID)
	if err != nil || !slices.Equal(sources[entry.Movie.SourcePath].AlternateVersions, entry.Movie.AlternateVersions) {
		t.Fatalf("scan baseline lost alternate sources: %+v, %v", sources, err)
	}
	entry.Movie.AlternateVersions = []AlternateVersion{extended}
	entry.AlternateVersionPaths = []string{extended.Path}
	entry.Fingerprint = "v1:replaced"
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	requireStoredAlternateVersions(t, database, id, []AlternateVersion{extended})
	entry.Movie.AlternateVersions = nil
	entry.AlternateVersionPaths = nil
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	requireStoredAlternateVersions(t, database, id, nil)
	var encoded string
	if err := database.db.QueryRow("SELECT alternate_versions FROM movies WHERE id=?", id).Scan(&encoded); err != nil || encoded != "[]" {
		t.Fatalf("explicitly cleared sources = %q, err=%v", encoded, err)
	}
}

// TestAlternateVersionsMergesUnusedStandaloneRows removes replaceable legacy siblings in the primary write transaction.
// t owns assertions for primary identity, user data, cleanup of valid legacy siblings, and preservation of invalid candidates.
func TestAlternateVersionsMergesUnusedStandaloneRows(t *testing.T) {
	database, libraryID := newFeatureStore(t)
	database.waitFeaturesReady()
	entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", "ABC-123"), "ABC-123")
	alternate := entry.Movie.AlternateVersions[0]
	legacy := ScannedMovie{
		Movie:  Movie{LibraryID: libraryID, SourcePath: alternate.Path, OutputDir: entry.Movie.OutputDir, Status: "success", Title: "Old standalone", Genres: []string{"Comedy"}},
		Actors: []ActorRef{{Name: "Legacy actor"}}, Fingerprint: "v1:legacy",
	}
	invalidPath := filepath.Join(entry.Movie.OutputDir, "ABC-123 - Invalid.strm")
	invalid := legacy
	invalid.Movie.SourcePath = invalidPath
	initial := entry
	initial.SyncAlternateVersions, initial.Movie.AlternateVersions = false, nil
	if err := database.SaveScannedMovies([]ScannedMovie{initial, legacy, invalid}); err != nil {
		t.Fatal(err)
	}
	primaryID, err := database.MovieIDByPath(entry.Movie.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	legacyID, err := database.MovieIDByPath(alternate.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.SetFavorite(primaryID, true); err != nil {
		t.Fatal(err)
	}
	before := requireStoredAlternateVersions(t, database, primaryID, nil)
	entry.AlternateVersionPaths = append(entry.AlternateVersionPaths, invalidPath)
	stats, err := database.SaveScannedMoviesWithStats([]ScannedMovie{entry})
	if err != nil || stats.AlternateRowsDeleted != 1 {
		t.Fatalf("merge stats=%+v err=%v", stats, err)
	}
	after := requireStoredAlternateVersions(t, database, primaryID, []AlternateVersion{alternate})
	if after.ID != before.ID || after.CreatedAt != before.CreatedAt {
		t.Fatalf("merge changed primary identity: before=%+v after=%+v", before, after)
	}
	if _, err := database.MovieIDByPath(alternate.Path); !NotFound(err) {
		t.Fatalf("legacy sibling %q survived merge: %v", alternate.Path, err)
	}
	if _, err := database.MovieIDByPath(invalidPath); err != nil {
		t.Fatalf("invalid candidate lost its existing standalone row: %v", err)
	}
	for _, table := range []string{"scan_fingerprints", "movie_actors", "movie_features"} {
		var count int
		if err := database.db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE movie_id=?", legacyID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("merged sibling kept %s rows=%d err=%v", table, count, err)
		}
	}
	data, err := database.Data(primaryID)
	if err != nil || !data.IsFavorite {
		t.Fatalf("merge changed primary user data: %+v, %v", data, err)
	}
}

// TestAlternateVersionsProtectsStandaloneConflicts keeps manual, user-owned, deleting, list-favorited, and foreign-library rows independent.
// t runs isolated cases and verifies both the preview conflict set and the scan transaction's final state.
func TestAlternateVersionsProtectsStandaloneConflicts(t *testing.T) {
	cases := []struct {
		name         string
		manual       bool
		userID       int64
		deleting     bool
		listFavorite bool
		otherLibrary bool
	}{
		{name: "manual", manual: true},
		{name: "other_user_data", userID: 7},
		{name: "deletion_in_progress", deleting: true},
		{name: "javdb_list_favorite", listFavorite: true},
		{name: "other_library", otherLibrary: true},
	}
	for _, testCase := range cases {
		// Each case owns a fresh store and one conflicting standalone sibling.
		t.Run(testCase.name, func(t *testing.T) {
			database, libraryID := newFeatureStore(t)
			database.waitFeaturesReady()
			entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", "ABC-123"), "ABC-123")
			alternate := entry.Movie.AlternateVersions[0]
			standalone := Movie{LibraryID: libraryID, SourcePath: alternate.Path, OutputDir: entry.Movie.OutputDir, Status: "success", Title: "Protected standalone"}
			if testCase.manual {
				standalone.Status = "manual"
			}
			if testCase.otherLibrary {
				library, err := database.AddLibrary("Other", filepath.Join(t.TempDir(), "other"))
				if err != nil {
					t.Fatal(err)
				}
				standalone.LibraryID = library.ID
			}
			standaloneID, err := database.UpsertMovie(standalone, 0, entry.ModTime)
			if err != nil {
				t.Fatal(err)
			}
			if testCase.userID != 0 {
				if err := database.ForUser(testCase.userID).SetFavorite(standaloneID, true); err != nil {
					t.Fatal(err)
				}
			}
			if testCase.deleting {
				if _, err := database.db.Exec("INSERT INTO movie_deletions(movie_id,state) VALUES(?,?)", standaloneID, "deleting"); err != nil {
					t.Fatal(err)
				}
			}
			if testCase.listFavorite {
				if err := database.InitializeAdministrator("alternate-admin", "long-password"); err != nil {
					t.Fatal(err)
				}
				if err := database.SaveJavdbListFavorite(JavdbListFavorite{LibraryID: libraryID, MovieID: standaloneID, ListID: "saved-list", Name: "Saved list"}); err != nil {
					t.Fatal(err)
				}
			}
			before, err := database.Movie(standaloneID)
			if err != nil {
				t.Fatal(err)
			}
			conflicts, err := database.AlternateVersionConflicts(libraryID, []string{entry.Movie.SourcePath, alternate.Path, filepath.Join(entry.Movie.OutputDir, "missing.strm")})
			if err != nil || len(conflicts) != 1 || !conflicts[alternate.Path] {
				t.Fatalf("conflicts=%v err=%v", conflicts, err)
			}
			stats, err := database.SaveScannedMoviesWithStats([]ScannedMovie{entry})
			if err != nil || stats.AlternateRowsDeleted != 0 {
				t.Fatalf("protected merge stats=%+v err=%v", stats, err)
			}
			primaryID, err := database.MovieIDByPath(entry.Movie.SourcePath)
			if err != nil {
				t.Fatal(err)
			}
			requireStoredAlternateVersions(t, database, primaryID, nil)
			after, err := database.Movie(standaloneID)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("protected standalone changed: before=%+v after=%+v err=%v", before, after, err)
			}
			if testCase.userID != 0 {
				data, err := database.ForUser(testCase.userID).Data(standaloneID)
				if err != nil || !data.IsFavorite {
					t.Fatalf("protected user state changed: %+v, %v", data, err)
				}
			}
			if testCase.deleting {
				var state string
				if err := database.db.QueryRow("SELECT state FROM movie_deletions WHERE movie_id=?", standaloneID).Scan(&state); err != nil || state != "deleting" {
					t.Fatalf("deletion state=%q err=%v", state, err)
				}
			}
			if testCase.listFavorite && !database.IsJavdbListFavorite(libraryID, "saved-list") {
				t.Fatal("version merge erased a saved JavDB list")
			}
		})
	}
}

// TestAlternateVersionsRechecksConflictsInsideScanTransaction covers user data saved after the scanner's preview query.
// t verifies that a later user write prevents sibling deletion and duplicate advertisement at commit time.
func TestAlternateVersionsRechecksConflictsInsideScanTransaction(t *testing.T) {
	database, libraryID := newFeatureStore(t)
	database.waitFeaturesReady()
	entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", "ABC-123"), "ABC-123")
	alternate := entry.Movie.AlternateVersions[0]
	standaloneID, err := database.UpsertMovie(Movie{LibraryID: libraryID, SourcePath: alternate.Path, Status: "success", Title: "Late user state"}, 0, entry.ModTime)
	if err != nil {
		t.Fatal(err)
	}
	conflicts, err := database.AlternateVersionConflicts(libraryID, entry.AlternateVersionPaths)
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("initial conflicts=%v err=%v", conflicts, err)
	}
	finished := make(chan error, 1)
	// The independent user write completes after preview and before the scan commits its previously built entry.
	go func() { finished <- database.ForUser(7).SetFavorite(standaloneID, true) }()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	stats, err := database.SaveScannedMoviesWithStats([]ScannedMovie{entry})
	if err != nil || stats.AlternateRowsDeleted != 0 {
		t.Fatalf("late protection stats=%+v err=%v", stats, err)
	}
	primaryID, err := database.MovieIDByPath(entry.Movie.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	requireStoredAlternateVersions(t, database, primaryID, nil)
	if current, err := database.MovieIDByPath(alternate.Path); err != nil || current != standaloneID {
		t.Fatalf("late protected row lost its identity: id=%d err=%v", current, err)
	}
	data, err := database.ForUser(7).Data(standaloneID)
	if err != nil || !data.IsFavorite {
		t.Fatalf("late user data was lost: %+v, %v", data, err)
	}
}

// TestAlternateVersionsBatchRollbackRestoresMergedRows checks failures after one version merge has tentatively executed.
// t verifies that metadata, alternate lists, removed sibling rows, fingerprints, actor relations, and user data roll back together.
func TestAlternateVersionsBatchRollbackRestoresMergedRows(t *testing.T) {
	cases := []struct {
		name    string
		trigger string
	}{
		{name: "feature_failure", trigger: `CREATE TRIGGER reject_alternate_batch BEFORE INSERT ON movie_features WHEN NEW.value='Rejected' BEGIN SELECT RAISE(ABORT,'feature rejected'); END;`},
		{name: "fingerprint_failure", trigger: `CREATE TRIGGER reject_alternate_batch BEFORE INSERT ON scan_fingerprints WHEN NEW.fingerprint='reject-fingerprint' BEGIN SELECT RAISE(ABORT,'fingerprint rejected'); END;`},
	}
	for _, testCase := range cases {
		// Each case rejects a later batch entry after the first entry has changed the version group.
		t.Run(testCase.name, func(t *testing.T) {
			database, libraryID := newFeatureStore(t)
			database.waitFeaturesReady()
			entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", "ABC-123"), "ABC-123")
			replacement := entry.Movie.AlternateVersions[0]
			original := AlternateVersion{Name: "Original", Path: filepath.Join(entry.Movie.OutputDir, "ABC-123 - Original.strm"), Container: "mp4"}
			initial := entry
			initial.Movie.AlternateVersions = []AlternateVersion{original}
			initial.AlternateVersionPaths = []string{original.Path}
			legacy := ScannedMovie{Movie: Movie{LibraryID: libraryID, SourcePath: replacement.Path, OutputDir: entry.Movie.OutputDir, Status: "success", Title: "Legacy sibling"}, Fingerprint: "v1:legacy", Actors: []ActorRef{{Name: "Legacy actor"}}}
			if err := database.SaveScannedMovies([]ScannedMovie{initial, legacy}); err != nil {
				t.Fatal(err)
			}
			primaryID, err := database.MovieIDByPath(entry.Movie.SourcePath)
			if err != nil {
				t.Fatal(err)
			}
			legacyID, err := database.MovieIDByPath(legacy.Movie.SourcePath)
			if err != nil {
				t.Fatal(err)
			}
			if err := database.SetFavorite(primaryID, true); err != nil {
				t.Fatal(err)
			}
			if err := database.SavePlayback(primaryID, 42_000_000, 3, "2026-12-02T00:00:00Z", 42_000_000); err != nil {
				t.Fatal(err)
			}
			before := requireStoredAlternateVersions(t, database, primaryID, []AlternateVersion{original})
			beforeLegacy, err := database.Movie(legacyID)
			if err != nil {
				t.Fatal(err)
			}
			beforeData, err := database.Data(primaryID)
			if err != nil {
				t.Fatal(err)
			}
			beforeFingerprints, err := database.ScanFingerprints(libraryID)
			if err != nil {
				t.Fatal(err)
			}
			beforeVersion := database.MovieMetadataVersion(primaryID)
			if _, err := database.db.Exec(testCase.trigger); err != nil {
				t.Fatal(err)
			}
			entry.Movie.Title, entry.Fingerprint = "Must roll back", "v1:wrong"
			entry.Actors = []ActorRef{{Name: "Wrong actor"}}
			rejected := ScannedMovie{Movie: Movie{LibraryID: libraryID, SourcePath: filepath.Join(entry.Movie.OutputDir, "rejected.strm"), Status: "success", Title: "Rejected", Genres: []string{"Rejected"}}, Fingerprint: "reject-fingerprint"}
			if _, err := database.SaveScannedMoviesWithStats([]ScannedMovie{entry, rejected}); err == nil {
				t.Fatal("later batch failure accepted")
			}
			after := requireStoredAlternateVersions(t, database, primaryID, []AlternateVersion{original})
			afterLegacy, err := database.Movie(legacyID)
			if err != nil || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeLegacy, afterLegacy) {
				t.Fatalf("failed merge committed movie changes: before=%+v after=%+v legacyBefore=%+v legacyAfter=%+v err=%v", before, after, beforeLegacy, afterLegacy, err)
			}
			afterData, err := database.Data(primaryID)
			if err != nil || beforeData != afterData {
				t.Fatalf("failed merge changed user data: before=%+v after=%+v err=%v", beforeData, afterData, err)
			}
			afterFingerprints, err := database.ScanFingerprints(libraryID)
			if err != nil || !reflect.DeepEqual(beforeFingerprints, afterFingerprints) {
				t.Fatalf("failed merge changed fingerprints: before=%v after=%v err=%v", beforeFingerprints, afterFingerprints, err)
			}
			if database.MovieMetadataVersion(primaryID) != beforeVersion {
				t.Fatal("failed merge published a metadata cache version")
			}
			actors, err := database.Actors(primaryID)
			if err != nil || len(actors) != 1 || actors[0].Name != "Original actor" {
				t.Fatalf("failed merge changed actor relations: %+v err=%v", actors, err)
			}
			if _, err := database.MovieIDByPath(rejected.Movie.SourcePath); !NotFound(err) {
				t.Fatalf("rejected movie survived failed batch: %v", err)
			}
		})
	}
}

// TestAlternateVersionsOrdinaryWritesPreserveSources verifies that scan-owned versions survive unrelated persistence paths.
// t checks ordinary upserts, scans without synchronization, actor writes, and scrape-result updates.
func TestAlternateVersionsOrdinaryWritesPreserveSources(t *testing.T) {
	database, libraryID := newFeatureStore(t)
	database.waitFeaturesReady()
	entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", "ABC-123"), "ABC-123")
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	id, err := database.MovieIDByPath(entry.Movie.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(entry.Movie.AlternateVersions)
	movie := entry.Movie
	movie.Title, movie.AlternateVersions = "Ordinary metadata update", nil
	if gotID, err := database.UpsertMovie(movie, 123, entry.ModTime); err != nil || gotID != id {
		t.Fatalf("ordinary upsert id=%d err=%v", gotID, err)
	}
	requireStoredAlternateVersions(t, database, id, want)
	entry.SyncAlternateVersions = false
	entry.Movie.Title, entry.Movie.AlternateVersions = "Ordinary scan", nil
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	requireStoredAlternateVersions(t, database, id, want)
	entry.Movie.AlternateVersions = []AlternateVersion{{Name: "Ignored", Path: filepath.Join(entry.Movie.OutputDir, "ignored.strm"), Container: "webm"}}
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	requireStoredAlternateVersions(t, database, id, want)
	if err := database.ReplaceActors(id, []ActorRef{{Name: "New actor"}}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetScrapeResult(id, "Scrape status changed"); err != nil {
		t.Fatal(err)
	}
	after := requireStoredAlternateVersions(t, database, id, want)
	if after.Title != "Ordinary scan" || after.LastScrapeError != "Scrape status changed" {
		t.Fatalf("ordinary writes did not persist their own changes: %+v", after)
	}
}

// TestAlternateVersionsClearWhenMovieBecomesTelevision checks the scanner's television transition for an existing source identity.
// t verifies that a television row clears its old movie alternates and remains readable across repeated scan writes.
func TestAlternateVersionsClearWhenMovieBecomesTelevision(t *testing.T) {
	database, libraryID := newFeatureStore(t)
	database.waitFeaturesReady()
	entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", "ABC-123"), "ABC-123")
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	id, err := database.MovieIDByPath(entry.Movie.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	requireStoredAlternateVersions(t, database, id, entry.Movie.AlternateVersions)
	television := ScannedMovie{
		Movie: Movie{
			LibraryID: libraryID, SourcePath: entry.Movie.SourcePath, OutputDir: entry.Movie.OutputDir,
			Status: "success", Title: "ABC-123 Episode",
			Television: &Television{SeriesPath: filepath.Join("/tmp/av", "ABC-123"), Season: 1, Episode: 1},
		},
		ModTime: entry.ModTime, Fingerprint: "v1:television",
	}
	for _, fingerprint := range []string{"v1:television", "v1:television-again"} {
		television.Fingerprint = fingerprint
		if err := database.SaveScannedMovies([]ScannedMovie{television}); err != nil {
			t.Fatal(err)
		}
		movie := requireStoredAlternateVersions(t, database, id, nil)
		if movie.Television == nil || movie.Television.Season != 1 || movie.Television.Episode != 1 {
			t.Fatalf("television scan was not stable: %+v", movie)
		}
		sources, err := database.ScanSources(libraryID)
		if err != nil || len(sources[entry.Movie.SourcePath].AlternateVersions) != 0 {
			t.Fatalf("television scan baseline retained movie alternates: %+v, %v", sources, err)
		}
	}
}

// TestAlternateVersionsInvalidMembershipRollsBack rejects incomplete source-group payloads.
// t verifies that an alternate absent from AlternateVersionPaths cannot partially rewrite its primary.
func TestAlternateVersionsInvalidMembershipRollsBack(t *testing.T) {
	database, libraryID := newFeatureStore(t)
	database.waitFeaturesReady()
	entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", "ABC-123"), "ABC-123")
	if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
	id, err := database.MovieIDByPath(entry.Movie.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	before := requireStoredAlternateVersions(t, database, id, entry.Movie.AlternateVersions)
	entry.Movie.Title = "Must roll back"
	entry.Fingerprint = "v1:invalid"
	entry.AlternateVersionPaths = nil
	if _, err := database.SaveScannedMoviesWithStats([]ScannedMovie{entry}); err == nil {
		t.Fatal("unlisted alternate was accepted")
	}
	after := requireStoredAlternateVersions(t, database, id, before.AlternateVersions)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("invalid membership changed primary: before=%+v after=%+v", before, after)
	}
	fingerprints, err := database.ScanFingerprints(libraryID)
	if err != nil || fingerprints[entry.Movie.SourcePath] != "v1:original" {
		t.Fatalf("invalid membership changed fingerprint: %v, %v", fingerprints, err)
	}
	if len(fingerprints) != 1 {
		t.Fatalf("invalid membership added movie fingerprints: %v", fingerprints)
	}
}

// TestAlternateVersionsDuplicateQueriesIncludeSources checks the member and full-selection read paths used by deletion previews.
// t verifies that alternate STRMs stay attached to each duplicate and to its selected keeper.
func TestAlternateVersionsDuplicateQueriesIncludeSources(t *testing.T) {
	database, libraryID := newFeatureStore(t)
	database.waitFeaturesReady()
	want := make(map[int64][]AlternateVersion)
	for _, folder := range []string{"first", "second"} {
		entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", folder, "ABC-123"), "ABC-123")
		entry.Movie.Number = "ABC-123"
		entry.Movie.AdditionalParts = []string{filepath.Join(entry.Movie.OutputDir, "ABC-123-CD2.strm")}
		if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
			t.Fatal(err)
		}
		id, err := database.MovieIDByPath(entry.Movie.SourcePath)
		if err != nil {
			t.Fatal(err)
		}
		want[id] = entry.Movie.AlternateVersions
	}
	members, err := database.DuplicateMovieMembers(context.Background(), libraryID, "ABC123", 20, 0)
	if err != nil || len(members.Items) != 2 || members.Total != 2 {
		t.Fatalf("duplicate members=%+v err=%v", members, err)
	}
	for _, movie := range members.Items {
		if !slices.Equal(movie.AlternateVersions, want[movie.ID]) || len(movie.AdditionalParts) != 1 {
			t.Fatalf("duplicate member lost dependencies: %+v", movie)
		}
	}
	encoded, err := json.Marshal(members.Items)
	if err != nil {
		t.Fatal(err)
	}
	var payload []map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &payload); err != nil || len(payload[0]["alternate_versions"]) == 0 {
		t.Fatalf("duplicate JSON omitted alternate_versions: %s, %v", encoded, err)
	}
	selection, err := database.DuplicateMovieSelection(context.Background(), libraryID, "oldest")
	if err != nil || len(selection) != 1 {
		t.Fatalf("duplicate selection=%+v err=%v", selection, err)
	}
	for _, movie := range []DuplicateSelectionMovie{selection[0].Movie, selection[0].Keep} {
		if !slices.Equal(movie.AlternateVersions, want[movie.ID]) || len(movie.AdditionalParts) != 1 {
			t.Fatalf("duplicate selection lost dependencies: %+v", movie)
		}
	}
}

// TestAlternateVersionsDuplicateQueriesRejectCorruptJSON refuses unsafe incomplete deletion inputs.
// t checks decoding failures for both the candidate and keeper sides of a duplicate selection.
func TestAlternateVersionsDuplicateQueriesRejectCorruptJSON(t *testing.T) {
	for _, corruptFolder := range []string{"first", "second"} {
		// The t callback owns a fresh pair and corrupts only the indicated candidate or keeper.
		t.Run(corruptFolder, func(t *testing.T) {
			database, libraryID := newFeatureStore(t)
			database.waitFeaturesReady()
			for _, folder := range []string{"first", "second"} {
				entry := alternateVersionEntry(libraryID, filepath.Join("/tmp/av", folder, "ABC-123"), "ABC-123")
				entry.Movie.Number = "ABC-123"
				if err := database.SaveScannedMovies([]ScannedMovie{entry}); err != nil {
					t.Fatal(err)
				}
				if folder == corruptFolder {
					if _, err := database.db.Exec("UPDATE movies SET alternate_versions='{' WHERE source_path=?", entry.Movie.SourcePath); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := database.DuplicateMovieMembers(context.Background(), libraryID, "ABC123", 20, 0); err == nil {
				t.Fatal("duplicate members accepted corrupt alternate JSON")
			}
			if _, err := database.DuplicateMovieSelection(context.Background(), libraryID, "oldest"); err == nil {
				t.Fatal("duplicate selection accepted corrupt alternate JSON")
			}
		})
	}
}
