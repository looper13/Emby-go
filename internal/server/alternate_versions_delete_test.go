package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"emby-go/internal/alist"
	"emby-go/internal/store"
)

// saveDeletionAlternates persists the version membership used by a deletion regression.
// t owns assertions, a supplies the database, movieID selects the primary and versions lists its alternate STRMs.
// It fails on read or scan-transaction errors.
func saveDeletionAlternates(t *testing.T, a *App, movieID int64, versions []store.AlternateVersion) {
	t.Helper()
	movie, err := a.db.Movie(movieID)
	if err != nil {
		t.Fatal(err)
	}
	movie.AlternateVersions = versions
	paths := make([]string, 0, len(versions))
	for _, version := range versions {
		paths = append(paths, version.Path)
	}
	entry := store.ScannedMovie{Movie: movie, SyncAlternateVersions: true, AlternateVersionPaths: paths}
	if err := a.db.SaveScannedMovies([]store.ScannedMovie{entry}); err != nil {
		t.Fatal(err)
	}
}

// TestDuplicateAlternateVersionsDeletionFlow checks the normal preview and signed deletion routes for grouped versions.
// t verifies every selected STRM is previewed and removed, while the retained movie stays present.
func TestDuplicateAlternateVersionsDeletionFlow(t *testing.T) {
	a, token, id, keepID, remote, sources := deletionFixture(t, 1)
	alternate := filepath.Join(filepath.Dir(sources[0]), "copy - 4K.strm")
	writeFile(t, alternate, a.configSnapshot().AListURL+"/d/115/alternate.mkv")
	remote.files["/115/alternate.mkv"] = alist.File{Name: "alternate.mkv", ID: "alternate", Size: 400, Modified: "today"}
	saveDeletionAlternates(t, a, id, []store.AlternateVersion{{Name: "4K", Path: alternate, Container: "mkv"}})

	contents := accountRequest(a, "GET", fmt.Sprintf("/api/admin/duplicates/items/%d/strm?key=ALDN001", id), token, "")
	var files duplicateSTRMContents
	if err := json.Unmarshal(contents.Body.Bytes(), &files); err != nil || contents.Code != http.StatusOK || len(files.Files) != 2 {
		t.Fatalf("STRM contents omitted a source, status=%d files=%+v err=%v", contents.Code, files.Files, err)
	}
	if files.Files[1].LocalPath != alternate || files.Files[1].Error != "" {
		t.Fatalf("alternate contents unavailable: %+v", files.Files[1])
	}
	items := selectedDuplicates(t, a, token, "shortest")
	if len(items) != 1 || items[0].Keep.ID != keepID || len(items[0].Movie.AlternateVersions) != 1 {
		t.Fatalf("selection omitted alternate membership: %+v", items)
	}
	preview := bulkPreview(t, a, token, items[0])
	if len(preview["files"].([]any)) != 2 || len(remote.removed) != 0 {
		t.Fatalf("preview source count or mutation mismatch: %+v", preview)
	}
	response := accountRequest(a, "DELETE", fmt.Sprintf("/api/admin/duplicates/items/%d", id), token, bulkDeleteBody(preview, items[0]))
	if response.Code != http.StatusNoContent || len(remote.removed) != 2 {
		t.Fatalf("grouped deletion status=%d removed=%v body=%s", response.Code, remote.removed, response.Body)
	}
	for _, source := range []string{sources[0], alternate} {
		if _, err := os.Stat(source); !os.IsNotExist(err) {
			t.Fatalf("deleted source remains: %s (%v)", source, err)
		}
	}
	keeper, err := a.db.Movie(keepID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keeper.SourcePath); err != nil {
		t.Fatal(err)
	}
}

// TestDuplicateSelectionRejectsAlternateMembershipChange checks fixed target and keeper snapshots.
// t verifies that adding a version after confirmation rejects the old signature before remote operations.
func TestDuplicateSelectionRejectsAlternateMembershipChange(t *testing.T) {
	for _, changed := range []string{"target", "keeper"} {
		// Each subtest mutates only changed's version list after a signed preview.
		t.Run(changed, func(t *testing.T) {
			a, token, id, keepID, remote, sources := deletionFixture(t, 1)
			item := selectedDuplicates(t, a, token, "shortest")[0]
			preview := bulkPreview(t, a, token, item)
			changedID := id
			if changed == "keeper" {
				changedID = keepID
			}
			alternate := filepath.Join(filepath.Dir(sources[0]), changed+" - New.strm")
			saveDeletionAlternates(t, a, changedID, []store.AlternateVersion{{Name: "New", Path: alternate}})
			reads := len(remote.readPaths)
			response := accountRequest(a, "DELETE", fmt.Sprintf("/api/admin/duplicates/items/%d", id), token, bulkDeleteBody(preview, item))
			if response.Code != http.StatusConflict || len(remote.readPaths) != reads || len(remote.removed) != 0 {
				t.Fatalf("changed version membership reached deletion, status=%d body=%s", response.Code, response.Body)
			}
		})
	}
}

// TestMovieFileDeletionIncludesAlternateAssets exercises the existing local-file deletion operation.
// t verifies alternate STRMs and their sidecars are removed together with the primary while a neighboring movie survives.
func TestMovieFileDeletionIncludesAlternateAssets(t *testing.T) {
	a := accountApp(t)
	library, err := a.db.AddLibrary("Versions", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(library.Path, "Example.strm")
	alternate := filepath.Join(library.Path, "Example - 4K.strm")
	nfo := filepath.Join(library.Path, "Example - 4K.nfo")
	subtitle := filepath.Join(library.Path, "Example - 4K.zh.srt")
	neighbor := filepath.Join(library.Path, "Other.strm")
	for _, source := range []string{primary, alternate, neighbor} {
		writeFile(t, source, "https://media.test/video.mp4")
	}
	writeFile(t, nfo, "<movie><title>Alternate</title></movie>")
	writeFile(t, subtitle, "1\n00:00:00,000 --> 00:00:01,000\nSubtitle\n")
	movie := store.Movie{LibraryID: library.ID, SourcePath: primary, OutputDir: library.Path, Title: "Example", Status: "success"}
	id, err := a.db.UpsertMovie(movie, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	saveDeletionAlternates(t, a, id, []store.AlternateVersion{{Name: "4K", Path: alternate}})
	movie, err = a.db.Movie(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.deleteMovieWithFiles(context.Background(), movie, library); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{primary, alternate, nfo, subtitle} {
		if _, err := os.Stat(source); !os.IsNotExist(err) {
			t.Fatalf("grouped source or sidecar remains: %s (%v)", source, err)
		}
	}
	if _, err := os.Stat(neighbor); err != nil {
		t.Fatal(err)
	}
}
